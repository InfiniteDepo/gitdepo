// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"sync/atomic"
	"testing"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// preparingProvider is a storage provider whose shares are not ready until ready is set, as an Azure storage
// account is while it is created.
type preparingProvider struct {
	ready *atomic.Bool
}

func (p preparingProvider) CreateShare(_ context.Context, share string) error {
	if !p.ready.Load() {
		return repostorage.ErrShareNotReady{Share: share}
	}
	return os.MkdirAll(repostorage.SharePath(share), os.ModePerm)
}

func (preparingProvider) Usage(context.Context, string) (int64, error) {
	return 0, nil
}

// A repository whose share is still being prepared is refused with a retryable answer (503, Retry-After), on the
// web, the API and a push that creates it, and created once the share is ready.
func TestRepoStorageShareNotReady(t *testing.T) {
	ready := &atomic.Bool{}
	repostorage.RegisterProvider("preparing-test", preparingProvider{ready: ready})
	defer test.MockVariableValue(&setting.RepoStorage.Provider, "preparing-test")()
	defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
	defer test.MockVariableValue(&setting.Repository.EnablePushCreateUser, true)()

	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		session := loginUser(t, "user2")
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteUser)
		retryAfter := strconv.Itoa(repostorage.ShareNotReadyRetryAfter)

		t.Run("API", func(t *testing.T) {
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/user/repos", &api.CreateRepoOption{Name: "not-ready-api"}).AddTokenAuth(token), http.StatusServiceUnavailable)
			assert.Equal(t, retryAfter, resp.Header().Get("Retry-After"))
			var apiErr api.APIError
			DecodeJSON(t, resp, &apiErr)
			assert.Equal(t, repostorage.ShareNotReadyMessage, apiErr.Message)
			assert.False(t, repoExists(t, "user2", "not-ready-api"))
		})

		t.Run("Web", func(t *testing.T) {
			resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", "/repo/create", map[string]string{
				"uid": "2", "repo_name": "not-ready-web",
			}), http.StatusServiceUnavailable)
			assert.Equal(t, retryAfter, resp.Header().Get("Retry-After"))
			assert.Contains(t, resp.Body.String(), "Storage for this repository is being prepared, try again in a minute")
			assert.False(t, repoExists(t, "user2", "not-ready-web"))
		})

		t.Run("Push", func(t *testing.T) {
			dir := t.TempDir()
			pushURL := *u
			pushURL.Path = "/user2/not-ready-push.git"
			pushURL.User = url.UserPassword("user2", userPassword)
			t.Run("Init", doGitInitTestRepository(dir, git.Sha1ObjectFormat))
			t.Run("AddRemote", doGitAddRemote(dir, "origin", &pushURL))
			assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", "master"), repostorage.ShareNotReadyMessage)
			assert.False(t, repoExists(t, "user2", "not-ready-push"))

			// a push whose share went away between the advertisement and the upload
			resp := MakeRequest(t, NewRequest(t, "POST", "/user2/not-ready-push.git/git-receive-pack").AddBasicAuth("user2"), http.StatusServiceUnavailable)
			assert.Equal(t, retryAfter, resp.Header().Get("Retry-After"))

			t.Run("Organization", func(t *testing.T) {
				defer test.MockVariableValue(&setting.Repository.EnablePushCreateOrg, true)()
				orgURL := pushURL
				orgURL.Path = "/org3/not-ready-push.git" // user2 owns org3
				t.Run("AddRemote", doGitAddRemote(dir, "org", &orgURL))
				assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "org", "master"), repostorage.ShareNotReadyMessage)
				assert.False(t, repoExists(t, "org3", "not-ready-push"))
			})

			ready.Store(true)
			t.Run("Push", doGitPushTestRepository(dir, "origin", "master"))
			assert.True(t, repoExists(t, "user2", "not-ready-push"))
		})

		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/user/repos", &api.CreateRepoOption{Name: "not-ready-api"}).AddTokenAuth(token), http.StatusCreated)
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		require.DirExists(t, repostorage.SharePath("u-"+strconv.FormatInt(user2.ID, 10)))
	})
}
