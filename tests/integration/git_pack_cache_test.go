// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/git/packcache"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The pack cache ([git.cache]) over git HTTP and SSH: a repeated clone is served from the cache, a push makes new
// entries, a user who may not read the repository gets nothing, deleting a repository or renaming its owner removes
// its packs, and with the cache off nothing changes.
func TestGitPackCache(t *testing.T) {
	cacheDir := t.TempDir()
	defer test.MockVariableValue(&setting.GitCache.Enabled, true)()
	defer test.MockVariableValue(&setting.GitCache.Path, cacheDir)()
	defer test.MockVariableValue(&setting.GitCache.MaxSize, int64(1<<30))()
	defer test.MockVariableValue(&setting.GitCache.MaxAge, time.Hour)()

	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{OwnerName: "user2", Name: "repo2"})
		require.True(t, repo.IsPrivate)
		repoURL := func(user string) *url.URL {
			r, _ := url.Parse(u.String())
			r.Path = "/user2/repo2.git"
			if user != "" {
				r.User = url.UserPassword(user, userPassword)
			}
			return r
		}
		clone := func(t *testing.T, user string) error {
			return git.Clone(t.Context(), repoURL(user).String(), filepath.Join(t.TempDir(), "clone"), git.CloneRepoOptions{Bare: true})
		}
		stats := func() packcache.Stats { return packcache.GetStats(cacheDir) }
		repoEntries := func() int {
			matches, err := filepath.Glob(filepath.Join(cacheDir, strconv.FormatInt(repo.ID, 10), "*.pack"))
			require.NoError(t, err)
			return len(matches)
		}

		t.Run("repeated clone is a hit", func(t *testing.T) {
			require.NoError(t, clone(t, "user2"))
			assert.EqualValues(t, 1, stats().Misses)
			assert.Equal(t, 1, repoEntries())
			require.NoError(t, clone(t, "user2"))
			assert.EqualValues(t, 1, stats().Misses)
			assert.EqualValues(t, 1, stats().Hits)
		})

		t.Run("no read access, no pack", func(t *testing.T) {
			before := stats()
			require.Error(t, clone(t, "user4"))
			require.Error(t, clone(t, ""))
			assert.Equal(t, before, stats())
		})

		t.Run("push invalidates", func(t *testing.T) {
			dst := filepath.Join(t.TempDir(), "work")
			require.NoError(t, git.Clone(t.Context(), repoURL("user2").String(), dst, git.CloneRepoOptions{}))
			doGitSetRemoteURL(dst, "origin", repoURL("user2"))(t)
			before := stats()

			generateCommitWithNewData(t, 1024, dst, "user2@example.com", "User Two", "cache-")
			doGitPushTestRepository(dst, "origin", "master")(t)

			require.NoError(t, clone(t, "user2"))
			after := stats()
			assert.Equal(t, before.Misses+1, after.Misses, "the cached pack is not served after the push")
			assert.Equal(t, before.Hits, after.Hits)
		})

		t.Run("over SSH", func(t *testing.T) {
			// serv runs as its own process and reads the config file: give it one with the cache on
			conf, err := os.ReadFile(setting.CustomConf)
			require.NoError(t, err)
			confPath := filepath.Join(t.TempDir(), "app.ini")
			require.NoError(t, os.WriteFile(confPath, append(conf, []byte("\n[git.cache]\nENABLED = true\nPATH = "+cacheDir+
				"\nMAX_SIZE = 1 GiB\nMAX_AGE = 1h\n")...), 0o600))
			defer test.MockVariableValue(&setting.CustomConf, confPath)()

			ctx := NewAPITestContext(t, "user2", "repo2", auth_model.AccessTokenScopeWriteUser)
			withKeyFile(t, "pack-cache", func(keyFile string) {
				doAPICreateUserKey(ctx, "pack-cache-key", keyFile)(t)
				sshURL := createSSHUrl("user2/repo2.git", u)
				_, err := packcache.Purge(git.PackCacheOptions(), repo.ID) // the HTTP clones' pack is the same one
				require.NoError(t, err)
				before := stats()
				for range 2 {
					require.NoError(t, git.Clone(t.Context(), sshURL.String(), filepath.Join(t.TempDir(), "clone"), git.CloneRepoOptions{Bare: true}))
				}
				after := stats()
				assert.Equal(t, before.Misses+1, after.Misses, "the first SSH clone builds")
				assert.Equal(t, before.Hits+1, after.Hits, "the second is served from the cache")
			})
		})

		t.Run("repository delete purges", func(t *testing.T) {
			ctx := NewAPITestContext(t, "user2", "pack-cache-delete", auth_model.AccessTokenScopeWriteUser, auth_model.AccessTokenScopeWriteRepository)
			var created api.Repository
			doAPICreateRepository(ctx, nil, git.Sha1ObjectFormat, func(t *testing.T, r api.Repository) { created = r })(t)
			r, _ := url.Parse(u.String())
			r.Path = "/user2/pack-cache-delete.git"
			r.User = url.UserPassword("user2", userPassword)
			require.NoError(t, git.Clone(t.Context(), r.String(), filepath.Join(t.TempDir(), "clone"), git.CloneRepoOptions{Bare: true}))
			dir := filepath.Join(cacheDir, strconv.FormatInt(created.ID, 10))
			require.DirExists(t, dir)

			doAPIDeleteRepository(ctx)(t)
			assert.NoDirExists(t, dir)
		})

		t.Run("owner rename purges", func(t *testing.T) {
			repo4 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{OwnerName: "user5", Name: "repo4"})
			r, _ := url.Parse(u.String())
			r.Path = "/user5/repo4.git"
			require.NoError(t, git.Clone(t.Context(), r.String(), filepath.Join(t.TempDir(), "clone"), git.CloneRepoOptions{Bare: true}))
			dir := filepath.Join(cacheDir, strconv.FormatInt(repo4.ID, 10))
			require.DirExists(t, dir)

			token := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteAdmin)
			MakeRequest(t, NewRequestWithValues(t, "POST", "/api/v1/admin/users/user5/rename", map[string]string{
				"new_name": "user5-renamed",
			}).AddTokenAuth(token), http.StatusNoContent)
			assert.NoDirExists(t, dir)
		})

		t.Run("cache off", func(t *testing.T) {
			defer test.MockVariableValue(&setting.GitCache.Enabled, false)()
			require.NoError(t, os.RemoveAll(cacheDir))
			require.NoError(t, clone(t, "user2"))
			assert.NoDirExists(t, cacheDir)
		})
	})
}
