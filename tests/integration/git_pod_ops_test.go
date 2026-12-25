// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The main instance's own heavy git work for a repository in a project runs in the project's Git pod (here an
// in-process `git-pod` handler): archive builds and raw diffs and patches give the same bytes as git run here, and a
// request the main instance refuses never reaches the pod.
func TestGitPodOps(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		group, err := repo_model.CreateRepoGroup(ctx, org3, "opspod", "")
		require.NoError(t, err)
		repo, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
			Name: "api", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID, IsPrivate: true,
		})
		require.NoError(t, err)
		share := repo.StorageShare
		require.True(t, strings.HasPrefix(share, "p-"), share)

		defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
		defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("t", 32))()
		var mu sync.Mutex
		var ops []string
		handler := gitpod.Handler(share)
		pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/op" {
				v, _ := url.ParseQuery(r.Header.Get("Gitdepo-Op"))
				mu.Lock()
				ops = append(ops, v.Get("op")+" "+v.Get("format")+v.Get("type"))
				mu.Unlock()
			}
			handler.ServeHTTP(w, r)
		}))
		defer pod.Close()
		defer test.MockVariableValue(&gitpod.Address, func(string) string { return pod.URL })()
		takeOps := func() []string {
			mu.Lock()
			defer mu.Unlock()
			got := ops
			ops = nil
			return got
		}
		_, err = repo_model.SetGitPodShares(ctx, map[string]string{share: repo_model.GitPodReady})
		require.NoError(t, err)

		gitRepo, err := gitrepo.OpenRepository(ctx, repo)
		require.NoError(t, err)
		defer gitRepo.Close()
		sha, err := gitRepo.GetBranchCommitID("main")
		require.NoError(t, err)
		local := func(f func(*bytes.Buffer) error) []byte {
			var b bytes.Buffer
			require.NoError(t, f(&b))
			return b.Bytes()
		}

		session := loginUser(t, user2.Name)
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadRepository)
		apiRepo := "/api/v1/repos/" + org3.Name + "/opspod/api/-"
		webRepo := "/" + org3.Name + "/opspod/api"

		t.Run("permission denied makes no pod call", func(t *testing.T) {
			takeOps()
			MakeRequest(t, NewRequest(t, "GET", webRepo+"/archive/main.zip"), http.StatusNotFound)
			MakeRequest(t, NewRequest(t, "GET", webRepo+"/commit/"+sha+".diff"), http.StatusNotFound)
			MakeRequest(t, NewRequest(t, "GET", apiRepo+"/archive/main.tar.gz"), http.StatusNotFound)
			MakeRequest(t, NewRequest(t, "GET", apiRepo+"/git/commits/"+sha+".patch"), http.StatusNotFound)
			assert.Empty(t, takeOps())
		})

		t.Run("archives", func(t *testing.T) {
			for _, c := range []struct {
				ext  string
				want []byte
			}{
				{"zip", local(func(b *bytes.Buffer) error {
					return gitRepo.CreateArchive(ctx, git.ZIP, b, setting.Repository.PrefixArchiveFiles, sha)
				})},
				{"tar.gz", local(func(b *bytes.Buffer) error {
					return gitRepo.CreateArchive(ctx, git.TARGZ, b, setting.Repository.PrefixArchiveFiles, sha)
				})},
				{"bundle", local(func(b *bytes.Buffer) error { return gitRepo.CreateBundle(ctx, sha, b) })},
			} {
				resp := MakeRequest(t, NewRequest(t, "GET", apiRepo+"/archive/main."+c.ext).AddTokenAuth(token), http.StatusOK)
				assert.Equal(t, c.want, resp.Body.Bytes(), c.ext)
			}
			assert.Equal(t, []string{"archive zip", "archive tar.gz", "bundle "}, takeOps())
		})

		t.Run("raw diff and patch", func(t *testing.T) {
			for _, diffType := range []git.RawDiffType{git.RawDiffNormal, git.RawDiffPatch} {
				want := local(func(b *bytes.Buffer) error { return git.GetRawDiff(gitRepo, sha, diffType, b) })
				resp := session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/commit/"+sha+"."+string(diffType)), http.StatusOK)
				assert.Equal(t, want, resp.Body.Bytes(), "web %s", diffType)
				resp = MakeRequest(t, NewRequest(t, "GET", apiRepo+"/git/commits/"+sha+"."+string(diffType)).AddTokenAuth(token), http.StatusOK)
				assert.Equal(t, want, resp.Body.Bytes(), "API %s", diffType)
			}
			assert.Equal(t, []string{"raw-diff diff", "raw-diff diff", "raw-diff patch", "raw-diff patch"}, takeOps())
			session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/commit/"+strings.Repeat("f", 40)+".diff"), http.StatusNotFound)
			assert.Len(t, takeOps(), 1)
		})

		t.Run("pod down: the main instance runs it", func(t *testing.T) {
			defer test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })()
			want := local(func(b *bytes.Buffer) error { return git.GetRawDiff(gitRepo, sha, git.RawDiffPatch, b) })
			resp := session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/commit/"+sha+".patch"), http.StatusOK)
			assert.Equal(t, want, resp.Body.Bytes())
		})

		t.Run("git pods off", func(t *testing.T) {
			defer test.MockVariableValue(&setting.GitPods.Enabled, false)()
			session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/commit/"+sha+".diff"), http.StatusOK)
			assert.Empty(t, takeOps())
		})
	})
}
