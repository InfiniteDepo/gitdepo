// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Git over HTTP of a repository in a project runs in the project's Git pod (here an in-process `git-pod` handler):
// a clone and a push go through it, the main instance only authenticates and authorizes, and the pod refuses tokens
// that aren't for its share. The relay takes only hook calls of repositories on the token's share.
func TestGitPodRouting(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		group, err := repo_model.CreateRepoGroup(ctx, org3, "podded", "")
		require.NoError(t, err)
		repo, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
			Name: "api", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID,
		})
		require.NoError(t, err)
		share := repo.StorageShare
		require.True(t, strings.HasPrefix(share, "p-"), share)

		defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
		defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("t", 32))()
		var mu sync.Mutex
		var served []string
		handler := gitpod.Handler(share)
		pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			served = append(served, r.URL.Query().Get("service")+" "+r.URL.Query().Get("advertise"))
			mu.Unlock()
			handler.ServeHTTP(w, r)
		}))
		defer pod.Close()
		defer test.MockVariableValue(&gitpod.Address, func(s string) string {
			if s == share {
				return pod.URL
			}
			return "http://127.0.0.1:1" // nothing listens
		})()

		repoURL := *u
		repoURL.Path = "/" + org3.Name + "/podded/api.git"
		repoURL.User = url.UserPassword(user2.Name, userPassword)
		dst := t.TempDir()

		// until the controller made the pod (or while its volume is missing), git runs on the main instance's mount
		t.Run("no Git pod yet", func(t *testing.T) {
			defer test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })()
			for _, state := range map[string]string{"none": "", "no volume": repo_model.GitPodNoVolume} {
				states := map[string]string{}
				if state != "" {
					states[share] = state
				}
				_, err := repo_model.SetGitPodShares(ctx, states)
				require.NoError(t, err)
				doGitClone(t.TempDir(), &repoURL)(t)
			}
			// Site administration names the share and the PV it waits for
			resp := loginUser(t, "user1").MakeRequest(t, NewRequest(t, "GET", "/admin/storage"), http.StatusOK)
			assert.Contains(t, NewHTMLParser(t, resp.Body).Find("table.git-pods-no-volume").Text(), share)
		})
		_, err = repo_model.SetGitPodShares(ctx, map[string]string{share: repo_model.GitPodReady})
		require.NoError(t, err)

		t.Run("clone", doGitClone(dst, &repoURL))
		t.Run("push", func(t *testing.T) {
			doGitCreateBranch(dst, "from-pod")(t)
			doGitAddSomeCommits(dst, "from-pod")(t)
			doGitPushTestRepository(dst, "origin", "from-pod")(t)
			// the hooks ran: post-receive recorded the branch
			_, err := git_model.GetBranch(ctx, repo.ID, "from-pod")
			require.NoError(t, err)
		})
		mu.Lock()
		assert.Subset(t, served, []string{"upload-pack 1", "upload-pack ", "receive-pack 1", "receive-pack "})
		mu.Unlock()

		t.Run("clone again", doGitClone(t.TempDir(), &repoURL))

		advertise := func(token string) int {
			req, err := http.NewRequest(http.MethodPost, pod.URL+"/git?"+url.Values{"folder": {repo.StorageFolder}, "service": {"upload-pack"}, "advertise": {"1"}}.Encode(), nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return resp.StatusCode
		}
		t.Run("pod refuses another project's token", func(t *testing.T) {
			for _, other := range []string{share + "-o9", "p-999999"} {
				token, err := gitpod.NewToken(other, repo.StorageFolder, "upload-pack", "", time.Now())
				require.NoError(t, err)
				assert.Equal(t, http.StatusUnauthorized, advertise(token), other)
			}
		})
		t.Run("pod takes a token once", func(t *testing.T) {
			token, err := gitpod.NewToken(share, repo.StorageFolder, "upload-pack", "", time.Now())
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, advertise(token))
			assert.Equal(t, http.StatusUnauthorized, advertise(token), "replayed")
		})

		t.Run("pod unreachable", func(t *testing.T) {
			defer test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })()
			for _, service := range []string{"git-upload-pack", "git-receive-pack"} {
				req := NewRequest(t, "GET", "/"+org3.Name+"/podded/api.git/info/refs?service="+service).AddBasicAuth(user2.Name)
				resp := MakeRequest(t, req, NoExpectedStatus)
				assert.Equal(t, strconv.Itoa(gitpod.UnavailableRetryAfter), resp.Header().Get("Retry-After"))
				assert.Contains(t, resp.Body.String(), gitpod.UnavailableMessage)
			}
		})

		t.Run("relay", func(t *testing.T) {
			relay := func(token, path string) int {
				req, err := http.NewRequest(http.MethodPost, strings.TrimSuffix(u.String(), "/")+gitpod.RelayPrefix+path, strings.NewReader(`{}`))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				return resp.StatusCode
			}
			token, err := gitpod.NewRelayToken(share, time.Now())
			require.NoError(t, err)
			other, err := gitpod.NewRelayToken(share+"-o9", time.Now())
			require.NoError(t, err)
			hook := "/hook/push-audit/" + strconv.FormatInt(repo.ID, 10)

			assert.Equal(t, http.StatusOK, relay(token, hook))
			assert.Equal(t, http.StatusUnauthorized, relay("", hook))
			assert.Equal(t, http.StatusForbidden, relay(other, hook), "a repository on another share")
			assert.Equal(t, http.StatusForbidden, relay(token, "/hook/push-audit/1"), "a repository on the legacy share")
			assert.Equal(t, http.StatusForbidden, relay(token, "/ssh/authorized_keys"), "not a hook route")
			assert.Equal(t, http.StatusForbidden, relay(token, "/hook/foo/hook/push-audit/"+strconv.FormatInt(repo.ID, 10)))
			assert.NotEqual(t, http.StatusForbidden, relay(token, "/hook/set-default-branch/"+strconv.FormatInt(repo.ID, 10)+"/feature%2Fx"),
				"a branch name with a slash")
			gitToken, err := gitpod.NewToken(share, repo.StorageFolder, "receive-pack", "", time.Now())
			require.NoError(t, err)
			assert.Equal(t, http.StatusUnauthorized, relay(gitToken, hook), "a token of the other direction")

			defer test.MockVariableValue(&setting.GitPods.Enabled, false)()
			assert.Equal(t, http.StatusNotFound, relay(token, hook))
		})
	})
}
