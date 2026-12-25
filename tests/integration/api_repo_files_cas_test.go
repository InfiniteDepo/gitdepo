// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/lfs"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAPIChangeFilesBaseSHA(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		auditFresh(t)
		token := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)
		tok, err := auth_model.GetAccessTokenBySHA(t.Context(), token)
		require.NoError(t, err)
		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/user/repos", &api.CreateRepoOption{Name: "cas", AutoInit: true, DefaultBranch: "main", Readme: "Default"}).AddTokenAuth(getUserToken(t, "user2", auth_model.AccessTokenScopeAll)), http.StatusCreated)
		repo, err := repo_model.GetRepositoryByOwnerAndName(t.Context(), "user2", "cas")
		require.NoError(t, err)
		const url = "/api/v1/repos/user2/cas/contents"

		head := func(t *testing.T) string {
			t.Helper()
			gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			id, err := gitRepo.GetRefCommitID(git.BranchPrefix + "main")
			require.NoError(t, err)
			return id
		}
		content := func(t *testing.T, path string) string {
			t.Helper()
			gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			commit, err := gitRepo.GetBranchCommit("main")
			require.NoError(t, err)
			blob, err := commit.GetBlobByPath(path)
			require.NoError(t, err)
			s, err := blob.GetContentBase64(1 << 20)
			require.NoError(t, err)
			b, err := base64.StdEncoding.DecodeString(s)
			require.NoError(t, err)
			return string(b)
		}
		b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
		change := func(base string, files ...*api.ChangeFileOperation) *api.ChangeFilesOptions {
			return &api.ChangeFilesOptions{FileOptions: api.FileOptions{BranchName: "main", Message: "agent change"}, BaseSHA: base, Files: files}
		}
		create := func(path, s string) *api.ChangeFileOperation {
			return &api.ChangeFileOperation{Operation: "create", Path: path, ContentBase64: b64(s)}
		}

		t.Run("lands on the base", func(t *testing.T) {
			base := head(t)
			since := auditMaxID(t)
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(base, create("a.txt", "a"), create("bin/x", "\x00\xff\x01"))).AddTokenAuth(token), http.StatusCreated)
			var res api.FilesResponse
			DecodeJSON(t, resp, &res)
			require.Len(t, res.Commit.Parents, 1)
			assert.Equal(t, base, res.Commit.Parents[0].SHA)
			assert.Equal(t, res.Commit.SHA, head(t))
			assert.Equal(t, "\x00\xff\x01", content(t, "bin/x"))

			// the push is recorded with the token as credential
			e := auditActivity(t, since, "activity.git.push")
			assert.Equal(t, audit_model.CredentialAccessToken, e.CredentialType)
			assert.Equal(t, tok.ID, e.CredentialID)
			assert.EqualValues(t, 2, e.ActorID)
			assert.Equal(t, repo.ID, e.RepoID)
		})

		t.Run("update, rename and delete without file SHAs", func(t *testing.T) {
			base := head(t)
			MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(base,
				&api.ChangeFileOperation{Operation: "update", Path: "b.txt", FromPath: "a.txt", ContentBase64: b64("b")},
				&api.ChangeFileOperation{Operation: "update", Path: "bin/x", ContentBase64: b64("y")},
				&api.ChangeFileOperation{Operation: "delete", Path: "README.md"},
			)).AddTokenAuth(token), http.StatusCreated)
			assert.Equal(t, "b", content(t, "b.txt"))
			assert.Equal(t, "y", content(t, "bin/x"))
			gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			commit, err := gitRepo.GetBranchCommit("main")
			require.NoError(t, err)
			for _, gone := range []string{"a.txt", "README.md"} {
				_, err := commit.GetTreeEntryByPath(gone)
				assert.True(t, git.IsErrNotExist(err), gone)
			}
		})

		t.Run("stale base is a conflict with the current commit", func(t *testing.T) {
			current := head(t)
			stale := strings.Repeat("1", 40)
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(stale, create("stale.txt", "x"))).AddTokenAuth(token), http.StatusConflict)
			var conflict api.ChangeFilesConflict
			DecodeJSON(t, resp, &conflict)
			assert.Equal(t, current, conflict.CurrentSHA)
			assert.Equal(t, current, head(t))
		})

		t.Run("malformed base", func(t *testing.T) {
			for _, base := range []string{"abc", strings.Repeat("g", 40), strings.Repeat("1", 64)} {
				MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(base, create("m.txt", "x"))).AddTokenAuth(token), http.StatusUnprocessableEntity)
			}
		})

		t.Run("50 parallel writers on one base", func(t *testing.T) {
			base := head(t)
			const writers = 50
			codes := make([]int, writers)
			bodies := make([]string, writers)
			var wg sync.WaitGroup
			for i := range writers {
				wg.Go(func() {
					req := NewRequestWithJSON(t, "POST", url, change(base, create(fmt.Sprintf("w/%d.txt", i), "w")))
					resp := MakeRequest(t, req.AddTokenAuth(token), NoExpectedStatus)
					codes[i], bodies[i] = resp.Code, resp.Body.String()
				})
			}
			wg.Wait()

			winner := head(t)
			wins := 0
			for i, code := range codes {
				switch code {
				case http.StatusCreated:
					wins++
				case http.StatusConflict:
					// a writer that lost the race learns the commit to rebase on
					assert.Contains(t, bodies[i], `"current_sha":"`+winner+`"`)
				default:
					t.Errorf("writer %d: %d %s", i, code, bodies[i])
				}
			}
			assert.Equal(t, 1, wins)
			gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			commit, err := gitRepo.GetCommit(winner)
			require.NoError(t, err)
			assert.Equal(t, base, commit.Parents[0].String())
		})

		t.Run("batch at the limit and above", func(t *testing.T) {
			defer test.MockVariableValue(&setting.Repository.Editor.MaxChangeFiles, 1000)()
			files := make([]*api.ChangeFileOperation, 1001)
			for i := range files {
				files[i] = create(fmt.Sprintf("batch/%04d.txt", i), fmt.Sprint(i))
			}
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(head(t), files...)).AddTokenAuth(token), http.StatusUnprocessableEntity)
			assert.Contains(t, resp.Body.String(), "at most 1000 files")

			resp = MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(head(t), files[:1000]...)).AddTokenAuth(token), http.StatusCreated)
			var res api.FilesResponse
			DecodeJSON(t, resp, &res)
			assert.Len(t, res.Files, 1000)
			assert.Equal(t, "999", content(t, "batch/0999.txt"))
		})

		t.Run("a path named twice", func(t *testing.T) {
			MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(head(t), create("d.txt", "1"), create("d.txt", "2"))).AddTokenAuth(token), http.StatusUnprocessableEntity)
			MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(head(t), create("f", "1"), create("f/g", "2"))).AddTokenAuth(token), http.StatusUnprocessableEntity)
		})

		t.Run("LFS threshold", func(t *testing.T) {
			defer test.MockVariableValue(&setting.LFS.StartServer, true)()
			defer test.MockVariableValue(&setting.Repository.Editor.LFSThreshold, 10)()
			big := strings.Repeat("x", 11)
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(head(t), create("big.bin", big))).AddTokenAuth(token), http.StatusUnprocessableEntity)
			assert.Contains(t, resp.Body.String(), "LFS threshold")
			MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(head(t), create("small.bin", "0123456789"))).AddTokenAuth(token), http.StatusCreated)

			// the .gitattributes of the same change applies, whatever its position
			MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(head(t), create("big.bin", big), create(".gitattributes", "*.bin filter=lfs diff=lfs merge=lfs -text\n"))).AddTokenAuth(token), http.StatusCreated)
			pointer, err := lfs.ReadPointerFromBuffer([]byte(content(t, "big.bin")))
			require.NoError(t, err)
			assert.EqualValues(t, 11, pointer.Size)
			_, err = git_model.GetLFSMetaObjectByOid(t.Context(), repo.ID, pointer.Oid)
			require.NoError(t, err)
		})

		t.Run("push rule", func(t *testing.T) {
			ctx := audit_model.WithSystem(t.Context(), "test")
			require.NoError(t, git_model.UpsertPushRule(ctx, &git_model.PushRule{RepoID: repo.ID, BannedFilePatterns: "*.exe"}))
			defer func() {
				require.NoError(t, git_model.UpsertPushRule(ctx, &git_model.PushRule{RepoID: repo.ID}))
			}()
			before := head(t)
			MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(before, create("tool.exe", "1"))).AddTokenAuth(token), http.StatusForbidden)
			assert.Equal(t, before, head(t))
		})

		t.Run("protection", func(t *testing.T) {
			ctx := audit_model.WithSystem(t.Context(), "test")
			require.NoError(t, git_model.UpdateProtectBranch(ctx, repo, &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "main", CanPush: true, ProtectedFilePatterns: "locked/*"}, git_model.WhitelistOptions{}))
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(head(t), create("ok.txt", "1"), create("locked/x", "2"))).AddTokenAuth(token), http.StatusForbidden)
			assert.Contains(t, resp.Body.String(), "locked/x")

			rule, err := git_model.GetProtectedBranchRuleByName(t.Context(), repo.ID, "main")
			require.NoError(t, err)
			rule.CanPush = false
			rule.ProtectedFilePatterns = ""
			require.NoError(t, git_model.UpdateProtectBranch(ctx, repo, rule, git_model.WhitelistOptions{}))
			before := head(t)
			MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(before, create("nopush.txt", "1"))).AddTokenAuth(token), http.StatusForbidden)
			assert.Equal(t, before, head(t))
		})

		t.Run("token without write", func(t *testing.T) {
			readToken := getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository)
			before := head(t)
			MakeRequest(t, NewRequestWithJSON(t, "POST", url, change(before, create("ro.txt", "1"))).AddTokenAuth(readToken), http.StatusForbidden)
			assert.Equal(t, before, head(t))
		})
	})
}
