// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	actions_model "forgejo.org/models/actions"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/gitrepo"
	api "forgejo.org/modules/structs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAPIGitRefCAS(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1}) // user2/repo1
		token := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)

		gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
		require.NoError(t, err)
		defer gitRepo.Close()
		// branch2 is a descendant of master
		head, err := gitRepo.GetBranchCommit("branch2")
		require.NoError(t, err)
		tip := head.ID.String()
		parent, err := gitRepo.GetBranchCommitID("master")
		require.NoError(t, err)

		patch := func(t *testing.T, token, ref, oldSHA, newSHA string, status int) *api.GitRefConflict {
			t.Helper()
			req := NewRequestWithJSON(t, "PATCH", "/api/v1/repos/user2/repo1/git/refs/"+ref, &api.UpdateGitRefOption{OldSHA: oldSHA, NewSHA: newSHA}).AddTokenAuth(token)
			resp := MakeRequest(t, req, status)
			if status == http.StatusConflict {
				conflict := &api.GitRefConflict{}
				DecodeJSON(t, resp, conflict)
				return conflict
			}
			if status == http.StatusOK || status == http.StatusCreated {
				var ref api.Reference
				DecodeJSON(t, resp, &ref)
				assert.Equal(t, newSHA, ref.Object.SHA)
			}
			return nil
		}
		refAt := func(t *testing.T, ref string) string {
			t.Helper()
			sha, err := gitRepo.GetRefCommitID("refs/" + ref)
			if err != nil {
				return ""
			}
			return sha
		}

		t.Run("create, move, delete", func(t *testing.T) {
			since := auditSinceID(t)
			patch(t, token, "heads/cas", "", parent, http.StatusCreated)
			assert.Equal(t, parent, refAt(t, "heads/cas"))
			assert.Equal(t, parent, patch(t, token, "heads/cas", "", tip, http.StatusConflict).CurrentSHA)

			// fast-forward, then back (a force push, allowed without a rule)
			assert.Equal(t, parent, patch(t, token, "heads/cas", strings.Repeat("2", 40), tip, http.StatusConflict).CurrentSHA)
			patch(t, token, "heads/cas", parent, tip, http.StatusOK)
			patch(t, token, "heads/cas", tip, parent, http.StatusOK)

			assert.Equal(t, parent, patch(t, token, "heads/cas", tip, "", http.StatusConflict).CurrentSHA)
			patch(t, token, "heads/cas", parent, "", http.StatusNoContent)
			assert.Empty(t, refAt(t, "heads/cas"))
			assert.Empty(t, patch(t, token, "heads/cas", parent, "", http.StatusConflict).CurrentSHA)

			// the post-receive hook ran: the branch table follows the push
			branch, err := git_model.GetBranch(t.Context(), repo.ID, "cas")
			require.NoError(t, err)
			assert.True(t, branch.IsDeleted)

			var actions []string
			for _, e := range auditSince(t, since) {
				if strings.HasPrefix(e.Action, "repo.branch.") && e.TargetName == "cas" {
					actions = append(actions, e.Action)
					assert.Contains(t, e.Data, `"via":"ref_update"`)
				}
			}
			assert.Equal(t, []string{"repo.branch.created", "repo.branch.updated", "repo.branch.updated", "repo.branch.deleted"}, actions)
		})

		t.Run("tags", func(t *testing.T) {
			since := auditSinceID(t)
			patch(t, token, "tags/cas-v1", "0000000000000000000000000000000000000000", parent, http.StatusCreated)
			patch(t, token, "tags/cas-v1", parent, tip, http.StatusOK)
			// the tag became a release row as after a push
			rel, err := repo_model.GetRelease(t.Context(), repo.ID, "cas-v1")
			require.NoError(t, err)
			assert.True(t, rel.IsTag)
			patch(t, token, "tags/cas-v1", tip, "", http.StatusNoContent)
			var actions []string
			for _, e := range auditSince(t, since) {
				if strings.HasPrefix(e.Action, "repo.tag.") {
					actions = append(actions, e.Action)
				}
			}
			assert.Equal(t, []string{"repo.tag.created", "repo.tag.updated", "repo.tag.deleted"}, actions)

			require.NoError(t, git_model.InsertProtectedTag(t.Context(), &git_model.ProtectedTag{RepoID: repo.ID, NamePattern: "cas-locked-*"}))
			patch(t, token, "tags/cas-locked-1", "", tip, http.StatusForbidden)
			assert.Empty(t, refAt(t, "tags/cas-locked-1"))
		})

		t.Run("refused refs and values", func(t *testing.T) {
			patch(t, token, "pull/1/head", "", tip, http.StatusUnprocessableEntity)
			patch(t, token, "pull-requests/1/from", "", tip, http.StatusUnprocessableEntity)
			patch(t, token, "notes/x", "", tip, http.StatusUnprocessableEntity)
			patch(t, token, "heads/merge-queue/master/1", "", tip, http.StatusUnprocessableEntity)
			patch(t, token, "heads/a..b", "", tip, http.StatusUnprocessableEntity)
			patch(t, token, "heads/short", "", tip[:10], http.StatusUnprocessableEntity)
			patch(t, token, "heads/missing", "", strings.Repeat("1", 40), http.StatusUnprocessableEntity)
			patch(t, token, "heads/tree", "", head.Tree.ID.String(), http.StatusUnprocessableEntity)
			patch(t, token, "heads/same", tip, tip, http.StatusUnprocessableEntity)
			patch(t, token, "heads/master", parent, "", http.StatusForbidden) // the default branch
		})

		t.Run("parallel updates with the same old SHA", func(t *testing.T) {
			patch(t, token, "heads/cas-race", "", parent, http.StatusCreated)
			const n = 8
			codes := make([]int, n)
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					req := NewRequestWithJSON(t, "PATCH", "/api/v1/repos/user2/repo1/git/refs/heads/cas-race", &api.UpdateGitRefOption{OldSHA: parent, NewSHA: tip}).AddTokenAuth(token)
					codes[i] = MakeRequest(t, req, NoExpectedStatus).Code
				})
			}
			wg.Wait()
			won := 0
			for _, code := range codes {
				switch code {
				case http.StatusOK:
					won++
				case http.StatusConflict:
				default:
					t.Errorf("unexpected status %d", code)
				}
			}
			assert.Equal(t, 1, won, "%v", codes)
			assert.Equal(t, tip, refAt(t, "heads/cas-race"))
		})

		t.Run("branch protection", func(t *testing.T) {
			patch(t, token, "heads/cas-locked", "", parent, http.StatusCreated)
			patch(t, token, "heads/cas-ff", "", tip, http.StatusCreated)
			require.NoError(t, git_model.UpdateProtectBranch(t.Context(), repo, &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "cas-locked"}, git_model.WhitelistOptions{}))
			require.NoError(t, git_model.UpdateProtectBranch(t.Context(), repo, &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "cas-ff", CanPush: true}, git_model.WhitelistOptions{}))

			patch(t, token, "heads/cas-locked", parent, tip, http.StatusForbidden)
			patch(t, token, "heads/cas-locked", parent, "", http.StatusForbidden)
			assert.Equal(t, parent, refAt(t, "heads/cas-locked"))

			// a move that is not a fast-forward is a force push
			patch(t, token, "heads/cas-ff", tip, parent, http.StatusForbidden)
			patch(t, token, "heads/cas-ff", tip, "", http.StatusForbidden)
			assert.Equal(t, tip, refAt(t, "heads/cas-ff"))
		})

		t.Run("permissions", func(t *testing.T) {
			readToken := getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository)
			patch(t, readToken, "heads/cas-perm", "", tip, http.StatusForbidden)
			// user4 can read the public repository but not write to it
			patch(t, getUserToken(t, "user4", auth_model.AccessTokenScopeWriteRepository), "heads/cas-perm", "", tip, http.StatusForbidden)
			assert.Empty(t, refAt(t, "heads/cas-perm"))
		})

		t.Run("job tokens", func(t *testing.T) {
			original := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47})
			t.Cleanup(func() {
				require.NoError(t, actions_model.UpdateTask(context.Background(), original, "repo_id", "owner_id", "token_permissions", "token_salt", "token_hash", "token_last_eight"))
			})
			taskToken := func(t *testing.T, permissions string) string {
				t.Helper()
				task := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47})
				task.RepoID, task.OwnerID, task.TokenPermissions = repo.ID, repo.OwnerID, permissions
				task.GenerateToken()
				require.NoError(t, actions_model.UpdateTask(t.Context(), task, "repo_id", "owner_id", "token_permissions", "token", "token_salt", "token_hash", "token_last_eight"))
				return task.Token
			}
			read := actions_model.TokenPermissions{unit.TypeCode: perm.AccessModeRead}
			// as for the other writes of a job token without the unit: the API answers 404
			patch(t, taskToken(t, read.Encode()), "heads/cas-job", "", tip, http.StatusNotFound)
			assert.Empty(t, refAt(t, "heads/cas-job"))

			write := actions_model.TokenPermissions{unit.TypeCode: perm.AccessModeWrite}
			jobToken := taskToken(t, write.Encode())
			patch(t, jobToken, "heads/cas-job", "", tip, http.StatusCreated)
			patch(t, jobToken, "heads/cas-job", tip, "", http.StatusNoContent)
		})

		t.Run("archived", func(t *testing.T) {
			_, err := db.GetEngine(t.Context()).Exec("UPDATE repository SET is_archived = ? WHERE id = ?", true, repo.ID)
			require.NoError(t, err)
			defer func() {
				_, err := db.GetEngine(context.Background()).Exec("UPDATE repository SET is_archived = ? WHERE id = ?", false, repo.ID)
				require.NoError(t, err)
			}()
			patch(t, token, fmt.Sprintf("heads/%s", "cas-archived"), "", tip, http.StatusLocked)
		})
	})
}
