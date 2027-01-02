// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpod

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With these variables set, the test binary is the SSH side of a git client (git's ext:: transport runs it with the
// service as its argument): it sends its stdin to StartSSH and git's output back, and exits with git's code, as serv
// does through the main instance.
const (
	extURL    = "GITPOD_TEST_URL"
	extKey    = "GITPOD_TEST_KEY"
	extShare  = "GITPOD_TEST_SHARE"
	extFolder = "GITPOD_TEST_FOLDER"
	extSeen   = "GITPOD_TEST_SEEN" // a file where the helper notes the GIT_PROTOCOL it got
)

func TestMain(m *testing.M) {
	if os.Getenv(extURL) != "" {
		os.Exit(sshHelper(os.Args[1]))
	}
	home, err := os.MkdirTemp("", "gitpod-git-home")
	if err != nil {
		panic(err)
	}
	setting.Git.HomePath = home
	if err := git.InitFull(context.Background()); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

func sshHelper(verb string) int {
	setting.GitPods.TokenKey = os.Getenv(extKey)
	Address = func(string) string { return os.Getenv(extURL) }
	if seen := os.Getenv(extSeen); seen != "" {
		_ = os.WriteFile(seen, []byte(os.Getenv("GIT_PROTOCOL")), 0o600)
	}
	env := []string{"GIT_PROTOCOL=" + os.Getenv("GIT_PROTOCOL"), "GITEA_REPO_ID=7"}
	s, err := StartSSH(context.Background(), os.Getenv(extShare), os.Getenv(extFolder), strings.TrimPrefix(verb, "git-"), env, os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 128
	}
	exit, stderr, err := s.Wait(os.Stdout)
	_, _ = os.Stderr.WriteString(stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 128
	}
	return exit
}

type sshPod struct {
	share, folder, dir string
	remote             string // the URL of the pod's repository for git: ext:: runs the test binary as the SSH side
	srv                *httptest.Server
	running            atomic.Int32 // POST /ssh requests in the handler
}

// newSSHPod serves a bare repository with one commit on share p-1 from an in-process Git pod.
func newSSHPod(t *testing.T) *sshPod {
	t.Cleanup(test.MockVariableValue(&setting.RepoStorage.SharesRoot, t.TempDir()))
	p := &sshPod{share: "p-1", folder: "7.git"}
	p.dir = filepath.Join(setting.RepoStorage.SharesRoot, p.share, p.folder)
	work := t.TempDir()
	gitRun(t, "", "init", "--bare", "-b", "main", p.dir)
	gitRun(t, p.dir, "config", "core.hooksPath", filepath.Join(p.dir, "hooks"))
	gitRun(t, "", "init", "-b", "main", work)
	require.NoError(t, os.WriteFile(filepath.Join(work, "README.md"), []byte("hello\n"), 0o600))
	gitRun(t, work, "add", "README.md")
	gitRun(t, work, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-m", "first")
	gitRun(t, work, "push", p.dir, "main")

	handler := Handler(p.share, nil)
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ssh" {
			p.running.Add(1)
			defer p.running.Add(-1)
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(p.srv.Close)
	t.Cleanup(test.MockVariableValue(&Address, func(string) string { return p.srv.URL }))
	exe, err := os.Executable()
	require.NoError(t, err)
	t.Setenv(extURL, p.srv.URL)
	t.Setenv(extKey, setting.GitPods.TokenKey)
	t.Setenv(extShare, p.share)
	t.Setenv(extFolder, p.folder)
	helper := filepath.Join(t.TempDir(), "ssh-side")
	require.NoError(t, os.WriteFile(helper, []byte("#!/bin/sh\nexec '"+exe+"' \"$@\"\n"), 0o700))
	p.remote = "ext::" + helper + " %S"
	return p
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitCmd(dir, args...)
	require.NoError(t, err, out)
	return out
}

func gitCmd(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-c", "protocol.ext.allow=always"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// git runs in the Git pod as over SSH: both directions stream at once, so clone, fetch, push, protocol v2 and
// upload-archive work, hook output and exit codes reach the client.
func TestSSHSession(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	p := newSSHPod(t)
	dst := filepath.Join(t.TempDir(), "clone")

	t.Run("clone", func(t *testing.T) {
		gitRun(t, "", "clone", p.remote, dst)
		assert.FileExists(t, filepath.Join(dst, "README.md"))
	})
	t.Run("push", func(t *testing.T) {
		require.NoError(t, os.WriteFile(filepath.Join(dst, "b.txt"), []byte("b\n"), 0o600))
		gitRun(t, dst, "add", "b.txt")
		gitRun(t, dst, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-m", "second")
		gitRun(t, dst, "push", "origin", "main:feature")
		assert.Contains(t, gitRun(t, p.dir, "branch"), "feature")
	})
	t.Run("protocol v2 fetch", func(t *testing.T) {
		seen := filepath.Join(t.TempDir(), "seen")
		t.Setenv(extSeen, seen)
		t.Setenv("GIT_PROTOCOL", "version=2") // ext:: passes no GIT_PROTOCOL of its own: as sshd does with AcceptEnv
		out := gitRun(t, dst, "-c", "protocol.version=2", "fetch", "origin", "feature")
		got, err := os.ReadFile(seen)
		require.NoError(t, err)
		assert.Equal(t, "version=2", string(got))
		assert.NotContains(t, out, "fatal")
		assert.Contains(t, gitRun(t, dst, "-c", "protocol.version=2", "ls-remote", "origin"), "refs/heads/feature")
	})
	t.Run("upload-archive", func(t *testing.T) {
		out := gitRun(t, "", "archive", "--remote="+p.remote, "--format=tar", "main", "README.md")
		assert.Contains(t, out, "hello")
	})
	t.Run("refused push", func(t *testing.T) {
		hook := filepath.Join(p.dir, "hooks", "pre-receive")
		require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\necho 'refused by the test hook' >&2\nexit 1\n"), 0o700))
		defer os.Remove(hook)
		out, err := gitCmd(dst, "push", "origin", "main:refused")
		require.Error(t, err)
		assert.Contains(t, out, "refused by the test hook", "the hook's output reaches the client")
		assert.Contains(t, out, "pre-receive hook declined")
		assert.NotContains(t, gitRun(t, p.dir, "branch"), "refused")
	})
	t.Run("exit code and stderr", func(t *testing.T) {
		defer test.MockVariableValue(&Address, func(string) string { return p.srv.URL })()
		// a repository git refuses to serve: git's stderr and exit code come back
		require.NoError(t, os.MkdirAll(filepath.Join(setting.RepoStorage.SharesRoot, p.share, "8.git"), 0o700))
		s, err := StartSSH(t.Context(), p.share, "8.git", "upload-pack", nil, strings.NewReader(""))
		require.NoError(t, err)
		var out bytes.Buffer
		exit, stderr, err := s.Wait(&out)
		require.NoError(t, err)
		assert.NotZero(t, exit)
		assert.Contains(t, stderr, "does not appear to be a git repository")
	})
}

// The pod's git stops when the request ends (the SSH session ended), and a token is for one SSH service only.
func TestSSHSessionCancel(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	p := newSSHPod(t)
	ctx, cancel := context.WithCancel(t.Context())
	stdinR, stdinW := io.Pipe()
	defer stdinW.Close()
	s, err := StartSSH(ctx, p.share, p.folder, "upload-pack", nil, stdinR)
	require.NoError(t, err)
	// the ref advertisement comes before the client sent anything
	buf := make([]byte, 4)
	_, err = io.ReadFull(s.resp.Body, buf)
	require.NoError(t, err)
	assert.Equal(t, int32(1), p.running.Load())
	cancel()
	_, _, err = s.Wait(io.Discard)
	require.Error(t, err)
	assert.Eventually(t, func() bool { return p.running.Load() == 0 }, 10*time.Second, 50*time.Millisecond, "git in the pod stopped")

	t.Run("tokens of other services", func(t *testing.T) {
		post := func(path, tokenService, service string) int {
			token, err := NewToken(p.share, p.folder, tokenService, "", time.Now())
			require.NoError(t, err)
			// a body that isn't sent yet: the refusal comes first, as the main instance sends serv's stdin only then
			body, open := io.Pipe()
			defer open.Close()
			req, err := http.NewRequest(http.MethodPost, p.srv.URL+path+"?folder="+p.folder+"&service="+service, body)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return resp.StatusCode
		}
		assert.Equal(t, http.StatusUnauthorized, post("/ssh", "upload-pack", "upload-pack"), "an HTTP token")
		token, err := NewToken(p.share, p.folder, "ssh-upload-pack", "", time.Now())
		require.NoError(t, err)
		require.Error(t, verify(token, p.share, p.folder, "upload-pack", "", time.Now()), "an SSH token over HTTP")
		assert.Equal(t, http.StatusUnauthorized, post("/ssh", "ssh-upload-pack", "receive-pack"), "another service")
		assert.Equal(t, http.StatusBadRequest, post("/ssh", "ssh-upload-archive--writer", "upload-archive--writer"))
	})
}

// Something that answers for a pod and refuses before reading the request (an HTTP/1 server then waits for the body
// before it answers) gets none of stdin, and StartSSH gives up after sshAnswerTimeout, though stdin stays open.
func TestSSHSessionRefusedEarly(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	defer test.MockVariableValue(&sshAnswerTimeout, time.Second)()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no endpoints", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	defer test.MockVariableValue(&Address, func(string) string { return srv.URL })()
	stdinR, stdinW := io.Pipe()
	defer stdinW.Close()
	start := time.Now()
	_, err := StartSSH(t.Context(), "p-1", "7.git", "upload-pack", nil, stdinR)
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Less(t, time.Since(start), 10*time.Second)
}
