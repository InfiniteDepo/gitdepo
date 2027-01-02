// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpod

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/gitblob"
	"forgejo.org/modules/log"
	"forgejo.org/modules/private"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
)

// errorTrailer is sent after git's output when git failed: the status is already 200 by then.
const errorTrailer = "Gitdepo-Git-Error"

// ExitTrailer and StderrTrailer end the answer of POST /ssh (and of the main instances' internal call that serv
// makes for it): git's exit code and the end of its stderr, URL-encoded.
const (
	ExitTrailer   = private.GitPodExitTrailer
	StderrTrailer = private.GitPodStderrTrailer
)

// maxSSHStderr is how much of git's stderr POST /ssh sends back: its end, where git says why it failed. Over SSH,
// receive-pack sends the hooks' output on the side band of stdout, as it comes.
const maxSSHStderr = 16 << 10

var safeGitProtocol = regexp.MustCompile(`^[0-9a-zA-Z]+=[0-9a-zA-Z]+(:[0-9a-zA-Z]+=[0-9a-zA-Z]+)*$`)

// Handler serves git for the repositories of one share, the only one this Git pod mounts: POST /git runs git on a
// folder of share for a request with a valid token not used before (see Run), POST /op runs one typed
// operation (see Open) the same way, GET /healthz answers once the share is
// mounted. With blobs, the repositories are in blob storage instead of on a mounted share: the request names the
// container, POST /op isn't served, and POST /head changes a repository's default branch (SetHead).
func Handler(share string, blobs *gitblob.Store) http.Handler {
	used := &usedTokens{ids: map[string]time.Time{}}
	ops := newOpSlots(max(setting.GitPods.MaxOperations, 1))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if _, err := os.Stat(repostorage.SharePath(share)); err != nil {
			http.Error(w, "share not mounted", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /git", func(w http.ResponseWriter, r *http.Request) { serveGit(w, r, share, used, blobs) })
	mux.HandleFunc("POST /op", func(w http.ResponseWriter, r *http.Request) {
		if blobs != nil {
			http.Error(w, "not served from blob storage", http.StatusServiceUnavailable)
			return
		}
		serveOp(w, r, share, used, ops)
	})
	mux.HandleFunc("POST /ssh", func(w http.ResponseWriter, r *http.Request) { serveSSH(w, r, share, used, blobs) })
	mux.HandleFunc("POST /head", func(w http.ResponseWriter, r *http.Request) { serveHead(w, r, share, used, blobs) })
	return mux
}

// serveHead changes the default branch of a repository in blob storage (SetHead); a pod without blobs refuses it.
func serveHead(w http.ResponseWriter, r *http.Request, share string, used *usedTokens, blobs *gitblob.Store) {
	if blobs == nil {
		http.Error(w, "this Git pod keeps repositories elsewhere", http.StatusBadRequest)
		return
	}
	folder, vars, ok := checkToken(w, r, share, used, headTokenService)
	if !ok {
		return
	}
	containerURL, branch := vars.Get(blobContainerVar), vars.Get(headVar)
	if containerURL == "" || len(vars[headVar]) != 1 || !gitblob.ValidBranch(branch) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := gitblob.SetHead(r.Context(), containerURL, branch); err != nil {
		log.Error("Git pod %s: set the default branch of %s: %v", share, folder, err)
		w.Header().Set("Retry-After", "10")
		http.Error(w, "repository storage unavailable", http.StatusServiceUnavailable)
	}
}

// gitEnv is the pod's environment without the variables that carry keys, for git and the hooks it runs.
func gitEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return strings.HasPrefix(k, "GITEA__GIT_PODS__") || k == ShareKeyEnv
	})
}

// pushContext is the context receive-pack runs in. With blobs it isn't the request's: killing git in the middle of a
// ref update would leave its lock files in the pod's copy. A client that goes away ends git's input instead.
func pushContext(r *http.Request, blobs *gitblob.Store) context.Context {
	if blobs != nil {
		return context.WithoutCancel(r.Context())
	}
	return r.Context()
}

func serveGit(w http.ResponseWriter, r *http.Request, share string, used *usedTokens, blobs *gitblob.Store) {
	q := r.URL.Query()
	folder, service := q.Get("folder"), q.Get("service")
	if service != "upload-pack" && service != "receive-pack" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	dir, env, done, ok := authorize(w, r, share, used, service, blobs)
	if !ok {
		return
	}
	defer done()

	var cmd *git.Command
	if service == "receive-pack" {
		cmd = git.NewCommand(pushContext(r, blobs), "receive-pack")
	} else {
		cmd = git.NewCommand(r.Context(), "upload-pack")
	}
	cmd.AddArguments("--stateless-rpc")
	if q.Get("advertise") == "1" {
		cmd.AddArguments("--advertise-refs")
	} else if service == "upload-pack" && setting.Git.Timeout.Clone > 0 {
		cmd.AddOptionFormat("--timeout=%d", setting.Git.Timeout.Clone)
	}
	cmd.AddDynamicArguments(dir)
	w.Header().Set("Trailer", errorTrailer)
	w.Header().Set("Content-Type", "application/octet-stream")
	var stderr bytes.Buffer
	if err := cmd.Run(&git.RunOpts{Dir: dir, Env: env, Stdin: r.Body, Stdout: w, Stderr: &stderr, UseContextTimeout: true}); err != nil {
		if !git.IsErrCanceledOrKilled(err) {
			log.Error("Git pod %s: %s in %s: %v - %s", share, service, folder, err, stderr.String())
		}
		reason := "git failed"
		if blobs != nil && strings.Contains(stderr.String(), gitblob.ErrRefMoved.Error()) {
			reason = gitblob.ErrRefMoved.Error() // Run tells the client
		}
		w.Header().Set(errorTrailer, reason)
	}
}

// authorize checks the request's folder and its token for tokenService (valid for this share and the forwarded
// variables, not used before) and returns the repository's directory and git's environment, or answers the refusal.
func authorize(w http.ResponseWriter, r *http.Request, share string, used *usedTokens, tokenService string, blobs *gitblob.Store) (dir string, env []string, done func(), ok bool) {
	folder, vars, ok := checkToken(w, r, share, used, tokenService)
	if !ok {
		return "", nil, nil, false
	}
	dir, env, done = repostorage.Path(share, folder), gitEnv(), func() {}
	containerURL := vars.Get(blobContainerVar)
	if (containerURL != "") != (blobs != nil) {
		http.Error(w, "this Git pod keeps repositories elsewhere", http.StatusBadRequest)
		return "", nil, nil, false
	}
	if blobs != nil {
		pushEnv, closeCopy, err := blobs.Open(r.Context(), dir, containerURL)
		if err != nil {
			log.Error("Git pod %s: read %s from blob storage: %v", share, folder, err)
			w.Header().Set("Retry-After", "10")
			http.Error(w, "repository storage unavailable", http.StatusServiceUnavailable)
			return "", nil, nil, false
		}
		done = closeCopy
		env = append(env, pushEnv)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		done()
		http.Error(w, "repository not found", http.StatusNotFound)
		return "", nil, nil, false
	}
	for k, v := range vars {
		if forwardedEnv[k] && len(v) == 1 && (k != "GIT_PROTOCOL" || safeGitProtocol.MatchString(v[0])) {
			env = append(env, k+"="+v[0])
		}
	}
	return dir, env, done, true
}

// checkToken checks the request's folder and its token for tokenService (valid for this share and the forwarded
// variables, not used before) and returns the folder and the variables, or answers the refusal.
func checkToken(w http.ResponseWriter, r *http.Request, share string, used *usedTokens, tokenService string) (folder string, vars url.Values, ok bool) {
	folder = r.URL.Query().Get("folder")
	if !repostorage.ValidFolder(folder) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return "", nil, false
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	encoded := r.Header.Get(envHeader)
	now := time.Now()
	id, expires, err := VerifyToken(token, share, folder, tokenService, encoded, now)
	if err == nil && !used.use(id, expires, now) {
		err = errors.New("token used before")
	}
	if err != nil {
		log.Warn("Git pod %s: refused a request for %s %s: %v", share, tokenService, folder, err)
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return "", nil, false
	}
	if vars, err = url.ParseQuery(encoded); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return "", nil, false
	}
	return folder, vars, true
}

// serveSSH runs git as over SSH (StartSSH): git reads the request body while its output streams back, and the answer
// ends with git's exit code and the end of its stderr as trailers. The request's end (the main instance's SSH
// session ended) kills git.
func serveSSH(w http.ResponseWriter, r *http.Request, share string, used *usedTokens, blobs *gitblob.Store) {
	// first: else a refusal would wait for the body, which the main instance sends only after the answer
	rc := http.NewResponseController(w)
	if err := rc.EnableFullDuplex(); err != nil {
		log.Error("Git pod %s: full duplex: %v", share, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	service := r.URL.Query().Get("service")
	if !slices.Contains(SSHServices, service) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	dir, env, done, ok := authorize(w, r, share, used, sshTokenService(service), blobs)
	if !ok {
		return
	}
	defer done()
	var cmd *git.Command
	switch service {
	case "upload-pack":
		cmd = git.NewCommand(r.Context(), "upload-pack") // no --timeout: local serv passes none either
	case "receive-pack":
		cmd = git.NewCommand(pushContext(r, blobs), "receive-pack")
	default:
		cmd = git.NewCommand(r.Context(), "upload-archive")
	}
	cmd.AddDynamicArguments(dir)

	// git's stdin is a pipe of our own, so git's end doesn't wait for the client to close the request body
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		log.Error("Git pod %s: pipe: %v", share, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	defer stdinR.Close()
	defer stdinW.Close()
	go func() {
		_, _ = io.Copy(stdinW, r.Body)
		stdinW.Close()
	}()

	w.Header().Set("Trailer", ExitTrailer+", "+StderrTrailer)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()
	stderr := &tailBuffer{max: maxSSHStderr}
	err = cmd.Run(&git.RunOpts{Dir: dir, Env: env, Stdin: stdinR, Stdout: FlushWriter{w, rc}, Stderr: stderr, UseContextTimeout: true})
	code := 0
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
		code = exitErr.ExitCode()
	} else if err != nil {
		code = 1
	}
	if err != nil && !git.IsErrCanceledOrKilled(err) {
		log.Debug("Git pod %s: %s in %s: %v", share, service, dir, err)
	}
	w.Header().Set(ExitTrailer, strconv.Itoa(code))
	w.Header().Set(StderrTrailer, url.QueryEscape(stderr.String()))
}

// FlushWriter sends every write to an HTTP answer at once: over SSH, git and its client take turns.
type FlushWriter struct {
	W  io.Writer
	RC *http.ResponseController
}

func (f FlushWriter) Write(p []byte) (int, error) {
	n, err := f.W.Write(p)
	if err == nil {
		err = f.RC.Flush()
	}
	return n, err
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > t.max {
		t.b = t.b[len(t.b)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }
