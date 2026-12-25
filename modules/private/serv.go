// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"forgejo.org/models/perm"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
)

// KeyAndOwner is the response from ServNoCommand: K is asymkey_model.PublicKey and U user_model.User. They are type
// parameters so that this package doesn't import the models, which the lean hook binary (cmd/gitdepo-hook) can't link.
type KeyAndOwner[K, U any] struct {
	Key   *K `json:"key"`
	Owner *U `json:"user"`
}

// ServNoCommand returns information about the provided key
func ServNoCommand[K, U any](ctx context.Context, keyID int64) (*K, *U, error) {
	reqURL := fmt.Sprintf("/api/internal/serv/none/%d", keyID)
	req := newInternalRequest(ctx, reqURL, "GET")
	keyAndOwner, extra := requestJSONResp(req, &KeyAndOwner[K, U]{})
	if extra.HasError() {
		return nil, nil, extra.Error
	}
	return keyAndOwner.Key, keyAndOwner.Owner, nil
}

// ServCommandResults are the results of a call to the private route serv
type ServCommandResults struct {
	IsWiki          bool
	DeployKeyKeyID  int64  // public key ID if the key is a deploy key
	KeyID           int64  // public key
	KeyName         string // this field is ambiguous, it can be the name of DeployKey, or the name of the PublicKey
	UserName        string
	UserEmail       string
	UserID          int64
	OwnerName       string
	GroupName       string // the project of a repository in one, from the database
	RepoName        string
	RepoID          int64
	StorageShare    string             // where the repository's git data is, from the database (repo_model.Repository)
	StorageFolder   string             // "" = at its names under the repository root
	ExpiresUnix     timeutil.TimeStamp // expiry of the key (deploy key or public key) used, 0 = never
	AuditCredential string             // "type:id" of the credential, for the LFS token's cred claim
	RequestID       string             // of the audit entries of this command, passed on to the hooks
	GitPod          bool               // git runs in the Git pod of the repository's project share (ServGitPod)
}

// ServCommand preps for a serv call
// repoName is `repo` or, for a repository in a project, `project/repo`.
// clientIP is the SSH client address, for the IP allowlist.
func ServCommand(ctx context.Context, keyID int64, ownerName, repoName string, mode perm.AccessMode, clientIP string, verbs ...string) (*ServCommandResults, ResponseExtra) {
	return servCommand(ctx, keyID, ownerName, repoName, mode, clientIP, false, verbs)
}

// ServBitbucketCommand is ServCommand for a Bitbucket path key/slug, which the server maps to the repository imported
// from it.
func ServBitbucketCommand(ctx context.Context, keyID int64, key, slug string, mode perm.AccessMode, clientIP string, verbs ...string) (*ServCommandResults, ResponseExtra) {
	return servCommand(ctx, keyID, key, slug, mode, clientIP, true, verbs)
}

func servCommand(ctx context.Context, keyID int64, ownerName, repoName string, mode perm.AccessMode, clientIP string, bitbucket bool, verbs []string) (*ServCommandResults, ResponseExtra) {
	var reqURL strings.Builder
	group, repoName, _ := strings.Cut(repoName, "/")
	if repoName == "" {
		group, repoName = "", group
	} else {
		group = url.PathEscape(group) + "/"
	}
	fmt.Fprintf(&reqURL, "/api/internal/serv/command/%d/%s/%s%s?mode=%d&ip=%s",
		keyID,
		url.PathEscape(ownerName),
		group,
		url.PathEscape(repoName),
		mode,
		url.QueryEscape(clientIP))
	for _, verb := range verbs {
		if verb != "" {
			fmt.Fprintf(&reqURL, "&verb=%s", url.QueryEscape(verb))
		}
	}
	if bitbucket {
		reqURL.WriteString("&bitbucket=true")
	}
	req := newInternalRequest(ctx, reqURL.String(), "GET")
	if setting.GitPods.Enabled {
		// the server wakes a Git pod scaled to zero before it answers
		req.SetTimeout(10*time.Second, max(InternalTimeout, setting.GitPods.WakeTimeout+30*time.Second))
	}
	return requestJSONResp(req, &ServCommandResults{})
}

// ServOperationSlot waits until the server gives this process one of its git operation slots, and holds it until
// release is called (or the process exits). holder names who asks (see git.AcquireOperation). A busy server answers
// with status 503 and a message for the user.
func ServOperationSlot(ctx context.Context, holder string) (release func(), extra ResponseExtra) {
	ctx, cancel := context.WithCancel(ctx)
	req := newInternalRequest(ctx, "/api/internal/serv/slot?holder="+url.QueryEscape(holder), "GET").SetTimeout(10*time.Second, 0)
	resp, err := req.Response()
	if err != nil {
		cancel()
		extra.UserMsg = "Internal Server Connection Error"
		extra.Error = fmt.Errorf("unable to contact gitea %q: %w", req.GoString(), err)
		return nil, extra
	}
	if resp.StatusCode != http.StatusOK {
		defer cancel()
		defer resp.Body.Close()
		var respErr Response
		_ = json.NewDecoder(resp.Body).Decode(&respErr)
		extra.StatusCode = resp.StatusCode
		extra.UserMsg = respErr.UserMsg
		if extra.UserMsg == "" {
			extra.UserMsg = "Internal Server Error (no message for end users)"
		}
		extra.Error = responseError{statusCode: resp.StatusCode, errorString: respErr.Err}
		return nil, extra
	}
	// the server keeps the slot until this connection closes
	return func() {
		resp.Body.Close()
		cancel()
	}, extra
}

// WriteLockLocation is where the repository's git data is while a ServWriteLock is held.
type WriteLockLocation struct {
	StorageShare  string `json:"storage_share"`
	StorageFolder string `json:"storage_folder"`
}

// ServWriteLock holds the repository's write lock (repo_module.LockWrite) for a push over SSH until release is called,
// and returns the repository's location then: a storage switch waits for the push, and the push goes to where the
// repository is once it may. A push that waited too long is refused with status 503 and a message for the user.
// lost is closed when the server ends the hold early (the lock was lost, or the server is going down): the push must
// stop then.
func ServWriteLock(ctx context.Context, repoID int64) (loc *WriteLockLocation, lost <-chan struct{}, release func(), extra ResponseExtra) {
	ctx, cancel := context.WithCancel(ctx)
	req := newInternalRequest(ctx, fmt.Sprintf("/api/internal/serv/write/%d", repoID), "GET").SetTimeout(10*time.Second, 0)
	resp, err := req.Response()
	if err != nil {
		cancel()
		extra.UserMsg = "Internal Server Connection Error"
		extra.Error = fmt.Errorf("unable to contact gitea %q: %w", req.GoString(), err)
		return nil, nil, nil, extra
	}
	release = func() {
		resp.Body.Close()
		cancel()
	}
	if resp.StatusCode != http.StatusOK {
		defer release()
		var respErr Response
		_ = json.NewDecoder(resp.Body).Decode(&respErr)
		extra.StatusCode = resp.StatusCode
		extra.UserMsg = respErr.UserMsg
		if extra.UserMsg == "" {
			extra.UserMsg = "Internal Server Error (no message for end users)"
		}
		extra.Error = responseError{statusCode: resp.StatusCode, errorString: respErr.Err}
		return nil, nil, nil, extra
	}
	// the server keeps the lock until this connection closes
	loc = &WriteLockLocation{}
	dec := json.NewDecoder(resp.Body)
	if err := dec.Decode(loc); err != nil {
		release()
		extra.UserMsg = "Internal Server Error (no message for end users)"
		extra.Error = fmt.Errorf("decode the repository location: %w", err)
		return nil, nil, nil, extra
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(io.Discard, resp.Body) // returns when the server ends the hold, or on release
	}()
	return loc, done, release, extra
}

// GitPodEnvHeader carries git's environment to ServGitPod, as gitpod.EncodeEnv encodes it; GitPodExitTrailer and
// GitPodStderrTrailer end ServGitPod's answer and a Git pod's: git's exit code and the end of its stderr, URL-encoded.
const (
	GitPodEnvHeader     = "Gitdepo-Env"
	GitPodExitTrailer   = "Gitdepo-Git-Exit"
	GitPodStderrTrailer = "Gitdepo-Git-Stderr"
)

// ServGitPod runs serv's git command (verb, on the repository or its wiki) in the Git pod of the repository's project
// share: stdin is sent to git and git's output copied to stdout as they come, and the end of git's stderr is written
// to stderr once git ended. ran is false when git must run in serv as before (the share has no Git pods now), and
// exit is git's exit code. A pod that can't be reached answers status 503 with a message for the user.
func ServGitPod(ctx context.Context, repoID int64, isWiki bool, verb, env string, stdin io.Reader, stdout, stderr io.Writer) (ran bool, exit int, extra ResponseExtra) {
	// nothing of stdin is sent before the server takes the command, so serv can still run git itself
	gate := NewGatedReader(stdin)
	defer gate.Decide(false)
	stop := context.AfterFunc(ctx, func() { gate.Decide(false) }) // a cancelled request waits for its body to end
	defer stop()
	req := newInternalRequest(ctx, fmt.Sprintf("/api/internal/serv/git-pod/%d?verb=%s&wiki=%t", repoID, url.QueryEscape(verb), isWiki), "POST").
		SetTimeout(10*time.Second, 0).Header(GitPodEnvHeader, env).Body(gate)
	resp, err := req.Response()
	if err != nil {
		extra.UserMsg = "Internal Server Connection Error"
		extra.Error = fmt.Errorf("unable to contact gitea %q: %w", req.GoString(), err)
		return false, 0, extra
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return false, 0, extra
	case http.StatusOK:
		gate.Decide(true)
	default:
		var respErr Response
		_ = json.NewDecoder(resp.Body).Decode(&respErr)
		extra.StatusCode = resp.StatusCode
		extra.UserMsg = respErr.UserMsg
		if extra.UserMsg == "" {
			extra.UserMsg = "Internal Server Error (no message for end users)"
		}
		extra.Error = responseError{statusCode: resp.StatusCode, errorString: respErr.Err}
		return false, 0, extra
	}
	if _, err := io.Copy(stdout, resp.Body); err != nil {
		extra.UserMsg = "Internal Server Connection Error"
		extra.Error = fmt.Errorf("copy git's output: %w", err)
		return true, 0, extra
	}
	exit, err = strconv.Atoi(resp.Trailer.Get(GitPodExitTrailer))
	if err != nil {
		extra.UserMsg = "Internal Server Error (no message for end users)"
		extra.Error = errors.New("git in the Git pod ended without an exit code")
		return true, 0, extra
	}
	msg, _ := url.QueryUnescape(resp.Trailer.Get(GitPodStderrTrailer))
	_, _ = io.WriteString(stderr, msg)
	return true, exit, extra
}

// GatedReader holds reads back until Decide: then they go to the reader it was made for, or end at once. A streamed
// request body that must not be sent before the answer's status is known (an HTTP/1 server that answers before it
// read the body may wait for all of it first).
type GatedReader struct {
	r       io.Reader
	once    sync.Once
	ok      bool
	decided chan struct{}
}

// NewGatedReader returns a GatedReader of r.
func NewGatedReader(r io.Reader) *GatedReader {
	return &GatedReader{r: r, decided: make(chan struct{})}
}

// Decide lets reads go to the reader (ok) or end them; only the first call counts.
func (g *GatedReader) Decide(ok bool) {
	g.once.Do(func() {
		g.ok = ok
		close(g.decided)
	})
}

func (g *GatedReader) Read(p []byte) (int, error) {
	<-g.decided
	if !g.ok {
		return 0, io.EOF
	}
	return g.r.Read(p)
}
