// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpod

import (
	"bytes"
	"errors"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/log"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
)

// errorTrailer is sent after git's output when git failed: the status is already 200 by then.
const errorTrailer = "Gitdepo-Git-Error"

var safeGitProtocol = regexp.MustCompile(`^[0-9a-zA-Z]+=[0-9a-zA-Z]+(:[0-9a-zA-Z]+=[0-9a-zA-Z]+)*$`)

// Handler serves git for the repositories of one share, the only one this Git pod mounts: POST /git runs git on a
// folder of share for a request with a valid token not used before (see Run), POST /op runs one typed
// operation (see Open) the same way, GET /healthz answers once the share is
// mounted.
func Handler(share string) http.Handler {
	used := &usedTokens{ids: map[string]time.Time{}}
	ops := make(chan struct{}, max(setting.GitPods.MaxOperations, 1))
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if _, err := os.Stat(repostorage.SharePath(share)); err != nil {
			http.Error(w, "share not mounted", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /git", func(w http.ResponseWriter, r *http.Request) { serveGit(w, r, share, used) })
	mux.HandleFunc("POST /op", func(w http.ResponseWriter, r *http.Request) { serveOp(w, r, share, used, ops) })
	return mux
}

// gitEnv is the pod's environment without the variables that carry keys, for git and the hooks it runs.
func gitEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return strings.HasPrefix(k, "GITEA__GIT_PODS__") || k == ShareKeyEnv
	})
}

func serveGit(w http.ResponseWriter, r *http.Request, share string, used *usedTokens) {
	q := r.URL.Query()
	folder, service := q.Get("folder"), q.Get("service")
	if (service != "upload-pack" && service != "receive-pack") || !repostorage.ValidFolder(folder) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	encoded := r.Header.Get(envHeader)
	now := time.Now()
	id, expires, err := VerifyToken(token, share, folder, service, encoded, now)
	if err == nil && !used.use(id, expires, now) {
		err = errors.New("token used before")
	}
	if err != nil {
		log.Warn("Git pod %s: refused a request for %s %s: %v", share, service, folder, err)
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}
	dir := repostorage.Path(share, folder)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		http.Error(w, "repository not found", http.StatusNotFound)
		return
	}
	vars, err := url.ParseQuery(encoded)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	env := gitEnv()
	for k, v := range vars {
		if forwardedEnv[k] && len(v) == 1 && (k != "GIT_PROTOCOL" || safeGitProtocol.MatchString(v[0])) {
			env = append(env, k+"="+v[0])
		}
	}

	var cmd *git.Command
	if service == "receive-pack" {
		cmd = git.NewCommand(r.Context(), "receive-pack")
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
		w.Header().Set(errorTrailer, "git failed")
	}
}
