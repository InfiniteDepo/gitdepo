// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"bytes"
	"encoding/base64"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepoIsEmpty(t *testing.T) {
	emptyRepo2Path := filepath.Join(testReposDir, "repo2_empty")
	repo, err := openRepositoryWithDefaultContext(emptyRepo2Path)
	require.NoError(t, err)
	defer repo.Close()
	isEmpty, err := repo.IsEmpty()
	require.NoError(t, err)
	assert.True(t, isEmpty)
}

func TestRepoGetDivergingCommits(t *testing.T) {
	bareRepo1Path := filepath.Join(testReposDir, "repo1_bare")
	do, err := GetDivergingCommits(t.Context(), bareRepo1Path, "master", "branch2", nil)
	require.NoError(t, err)
	assert.Equal(t, DivergeObject{
		Ahead:  1,
		Behind: 5,
	}, do)

	do, err = GetDivergingCommits(t.Context(), bareRepo1Path, "master", "master", nil)
	require.NoError(t, err)
	assert.Equal(t, DivergeObject{
		Ahead:  0,
		Behind: 0,
	}, do)

	do, err = GetDivergingCommits(t.Context(), bareRepo1Path, "master", "test", nil)
	require.NoError(t, err)
	assert.Equal(t, DivergeObject{
		Ahead:  0,
		Behind: 2,
	}, do)
}

func TestCloneCredentials(t *testing.T) {
	calledWithoutPassword := false
	credentialsFile := ""

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/info/refs" {
			return
		}

		// Get basic authorization.
		auth, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Basic ")
		if !ok {
			w.Header().Set("WWW-Authenticate", `Basic realm="Forgejo"`)
			http.Error(w, "require credentials", http.StatusUnauthorized)
			return
		}

		rawAuth, err := base64.StdEncoding.DecodeString(auth)
		require.NoError(t, err)

		user, password, ok := bytes.Cut(rawAuth, []byte{':'})
		assert.True(t, ok)

		// First time around Git must try without password (password was removed from the clone URL to not appear as argument).
		if len(password) == 0 {
			assert.EqualValues(t, "oauth2", user)
			calledWithoutPassword = true

			w.Header().Set("WWW-Authenticate", `Basic realm="Forgejo"`)
			http.Error(w, "require credentials", http.StatusUnauthorized)
			return
		}

		assert.EqualValues(t, "oauth2", user)
		assert.EqualValues(t, "some_token", password)

		tmpDir := os.TempDir()

		// Verify that the credential store was used.
		files, err := fs.Glob(os.DirFS(tmpDir), "forgejo-clone-credentials-*")
		require.NoError(t, err)
		for _, fileName := range files {
			credentialsFile = filepath.Join(tmpDir, fileName)
			fileContent, err := os.ReadFile(credentialsFile)
			require.NoError(t, err)

			assert.True(t, bytes.Contains(fileContent, []byte(`http`)), string(fileContent))
		}
	}))

	serverURL, err := url.Parse(server.URL)
	require.NoError(t, err)

	serverURL.User = url.UserPassword("oauth2", "some_token")

	require.NoError(t, Clone(t.Context(), serverURL.String(), t.TempDir(), CloneRepoOptions{}))

	assert.True(t, calledWithoutPassword)
	assert.NotEmpty(t, credentialsFile)

	// Check that the credential file is gone.
	_, err = os.Stat(credentialsFile)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestAuthorizationHeaderEnv(t *testing.T) {
	from, err := url.Parse("https://user:pw@bitbucket.example.com:8443/scm/proj/repo.git")
	require.NoError(t, err)

	envs := authorizationHeaderEnv([]string{"HOME=/h", "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=a.b"}, from, "Bearer tok")
	assert.Equal(t, []string{
		"HOME=/h",
		"GIT_CONFIG_KEY_0=a.b",
		"GIT_CONFIG_KEY_2=http.https://bitbucket.example.com:8443/.extraHeader",
		"GIT_CONFIG_VALUE_2=Authorization: Bearer tok",
		"GIT_CONFIG_COUNT=3",
	}, envs)

	envs = authorizationHeaderEnv([]string{"HOME=/h"}, from, "Bearer tok")
	assert.Equal(t, []string{
		"HOME=/h",
		"GIT_CONFIG_KEY_0=http.https://bitbucket.example.com:8443/.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Bearer tok",
		"GIT_CONFIG_COUNT=1",
	}, envs)

	local, err := url.Parse("/srv/repo.git")
	require.NoError(t, err)
	assert.Equal(t, []string{"HOME=/h"}, authorizationHeaderEnv([]string{"HOME=/h"}, local, "Bearer tok"))
}

// TestCloneAuthorizationHeader checks that git sends the header to the clone URL's origin.
func TestCloneAuthorizationHeader(t *testing.T) {
	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		got = append(got, req.Header.Get("Authorization"))
		http.Error(w, "nope", http.StatusForbidden)
	}))
	defer server.Close()

	require.Error(t, Clone(t.Context(), server.URL+"/scm/proj/repo.git", t.TempDir(), CloneRepoOptions{AuthorizationHeader: "Bearer tok"}))
	require.NotEmpty(t, got)
	assert.Equal(t, "Bearer tok", got[0])
}

func TestInitRepositoryWithNoTemplates(t *testing.T) {
	tests := []struct {
		name string // description of this test case
		// Named input parameters for target function.
		bare             bool
		objectFormatName string
	}{
		{
			name:             "Bare sha1 repo",
			bare:             true,
			objectFormatName: Sha1ObjectFormat.Name(),
		},
		{
			name:             "Non-bare sha1 repo",
			bare:             false,
			objectFormatName: Sha1ObjectFormat.Name(),
		},
		{
			name:             "Bare sha256 repo",
			bare:             true,
			objectFormatName: Sha256ObjectFormat.Name(),
		},
		{
			name:             "Non-bare sha256 repo",
			bare:             false,
			objectFormatName: Sha256ObjectFormat.Name(),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !IsValidObjectFormat(tt.objectFormatName) {
				t.Skip("not supported")
				return
			}

			repoPath := t.TempDir()

			err := InitRepository(t.Context(), repoPath, tt.bare, tt.objectFormatName)
			require.NoError(t, err, "couldn't init repository")

			_, err = os.Stat(repoPath + "/hooks")
			require.ErrorIs(t, err, os.ErrNotExist, "hooks directory shouldn't exist")

			_, err = os.Stat(repoPath + "/description")
			require.ErrorIs(t, err, os.ErrNotExist, "description file shouldn't exist")

			_, err = os.Stat(repoPath + "/info")
			require.ErrorIs(t, err, os.ErrNotExist, "info directory shouldn't exist")
		})
	}
}

func TestPushRefMovedDuringPush(t *testing.T) {
	ctx := t.Context()
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
		out, err := cmd.Output()
		require.NoError(t, err, args)
		return strings.TrimSpace(string(out))
	}
	remote := t.TempDir()
	local := t.TempDir()
	run(remote, "init", "--bare", "-b", "main")
	run(local, "init", "-b", "main")
	run(local, "commit", "--allow-empty", "-m", "one")
	run(local, "push", remote, "main")
	moved := run(local, "commit-tree", "-m", "moved", "HEAD^{tree}", "-p", "HEAD")
	run(local, "push", remote, moved+":refs/heads/moved")
	run(local, "commit", "--allow-empty", "-m", "two")

	// the git home sets core.hooksPath to the shared hooks, so point it back at the repository's own
	run(remote, "config", "core.hooksPath", filepath.Join(remote, "hooks"))
	// another push moves main after this one read it, so receive-pack can't lock the ref at the value it expects
	hook := filepath.Join(remote, "hooks", "pre-receive")
	require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\necho "+moved+" > refs/heads/main\n"), 0o755))
	err := Push(ctx, local, PushOptions{Remote: remote, Branch: "main"})
	require.Error(t, err)
	assert.True(t, IsErrPushOutOfDate(err), "%v", err)
}
