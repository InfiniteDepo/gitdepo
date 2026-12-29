// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/services/branchworkflow"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAPIGitRefCAS(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1}) // user2/repo1
		token := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)
		// the actor of the changes this test makes itself (rules, tokens, projects)
		sys := audit_model.WithSystem(db.DefaultContext, "test")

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
				require.NotNil(t, ref.Object)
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

		// newCommit makes a commit on top of master that no ref points at
		newCommit := func(t *testing.T, message string) string {
			t.Helper()
			stdout, _, err := git.NewCommand(t.Context(), "commit-tree", "-p").AddDynamicArguments(parent).AddOptionValues("-m", message).AddDynamicArguments(head.Tree.ID.String()).
				RunStdString(&git.RunOpts{Dir: repo.RepoPath(), Env: []string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com"}})
			require.NoError(t, err)
			return strings.TrimSpace(stdout)
		}
		// setRef moves a ref behind the API's back, as another push would
		setRef := func(ref, sha string) {
			_, _, err := git.NewCommand(db.DefaultContext, "update-ref").AddDynamicArguments("refs/"+ref, sha).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
			assert.NoError(t, err)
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

		t.Run("the pusher is recorded", func(t *testing.T) {
			since := auditSinceID(t)
			patch(t, token, "heads/cas-pusher", "", parent, http.StatusCreated)
			var created *audit_model.Entry
			for _, e := range auditSince(t, since) {
				if e.Action == "repo.branch.created" {
					created = e
				}
			}
			require.NotNil(t, created)
			assert.Equal(t, audit_model.ActorUser, created.ActorType)
			assert.EqualValues(t, 2, created.ActorID)
			assert.Equal(t, "user2", created.ActorName)
			assert.Equal(t, audit_model.CredentialAccessToken, created.CredentialType)
			assert.Equal(t, repo.ID, created.RepoID)
			assert.Equal(t, parent, auditData(t, created)["commit"])
			// the push itself is the user's too
			branch, err := git_model.GetBranch(t.Context(), repo.ID, "cas-pusher")
			require.NoError(t, err)
			assert.EqualValues(t, 2, branch.PusherID)
		})

		t.Run("the ref moves between the check and the push", func(t *testing.T) {
			moved, moved2 := newCommit(t, "moved"), newCommit(t, "moved again")
			race := func(t *testing.T, ref, oldSHA, newSHA, movedTo string) {
				t.Helper()
				defer test.MockVariableValue(&repo_service.RefCASBeforePush, func() { setRef(ref, movedTo) })()
				assert.Equal(t, movedTo, patch(t, token, ref, oldSHA, newSHA, http.StatusConflict).CurrentSHA)
				assert.Equal(t, movedTo, refAt(t, ref), "the other change stays")
			}
			patch(t, token, "heads/cas-lease", "", parent, http.StatusCreated)
			t.Run("move", func(t *testing.T) { race(t, "heads/cas-lease", parent, tip, moved) })
			t.Run("delete", func(t *testing.T) { race(t, "heads/cas-lease", moved, "", moved2) })
			t.Run("create a tag", func(t *testing.T) { race(t, "tags/cas-lease-tag", "", tip, moved) })
			t.Run("create a branch", func(t *testing.T) { race(t, "heads/cas-lease-new", "", tip, moved) })
		})

		t.Run("parallel updates to different SHAs", func(t *testing.T) {
			patch(t, token, "heads/cas-race-many", "", parent, http.StatusCreated)
			const n = 6
			commits := make([]string, n)
			for i := range n {
				commits[i] = newCommit(t, fmt.Sprintf("racer %d", i))
			}
			resps := make([]*httptest.ResponseRecorder, n)
			var wg sync.WaitGroup
			for i := range n {
				wg.Go(func() {
					req := NewRequestWithJSON(t, "PATCH", "/api/v1/repos/user2/repo1/git/refs/heads/cas-race-many", &api.UpdateGitRefOption{OldSHA: parent, NewSHA: commits[i]}).AddTokenAuth(token)
					resps[i] = MakeRequest(t, req, NoExpectedStatus)
				})
			}
			wg.Wait()
			final := refAt(t, "heads/cas-race-many")
			won := 0
			for i, resp := range resps {
				switch resp.Code {
				case http.StatusOK:
					won++
					assert.Equal(t, commits[i], final, "the ref is at the winner's SHA")
				case http.StatusConflict:
					conflict := &api.GitRefConflict{}
					DecodeJSON(t, resp, conflict)
					assert.Equal(t, final, conflict.CurrentSHA)
				default:
					t.Errorf("unexpected status %d: %s", resp.Code, resp.Body.String())
				}
			}
			assert.Equal(t, 1, won)
		})

		t.Run("a failed audit entry after the push", func(t *testing.T) {
			insert := audit_model.InsertEntry
			failed := false
			defer test.MockVariableValue(&audit_model.InsertEntry, func(ctx context.Context, e *audit_model.Entry) error {
				if e.Action == "repo.branch.created" && e.TargetName == "cas-audit" {
					failed = true
					return errors.New("audit down")
				}
				return insert(ctx, e)
			})()
			patch(t, token, "heads/cas-audit", "", parent, http.StatusCreated)
			assert.True(t, failed)
			assert.Equal(t, parent, refAt(t, "heads/cas-audit"))
		})

		t.Run("a push that fails after it was applied", func(t *testing.T) {
			defer test.MockVariableValue(&repo_service.RefCASAfterPush, func(err error) error {
				if err != nil {
					return err
				}
				return errors.New("exit status 1")
			})()
			patch(t, token, "heads/cas-applied", "", parent, http.StatusCreated)
			patch(t, token, "heads/cas-applied", parent, tip, http.StatusOK)
			assert.Equal(t, tip, refAt(t, "heads/cas-applied"))
			patch(t, token, "heads/cas-applied", tip, "", http.StatusNoContent)
			assert.Empty(t, refAt(t, "heads/cas-applied"))
		})

		t.Run("the answer is what the repository holds", func(t *testing.T) {
			moved := newCommit(t, "moved after the push")
			defer test.MockVariableValue(&repo_service.RefCASAfterPush, func(err error) error {
				setRef("heads/cas-echo", moved)
				return err
			})()
			req := NewRequestWithJSON(t, "PATCH", "/api/v1/repos/user2/repo1/git/refs/heads/cas-echo", &api.UpdateGitRefOption{NewSHA: parent}).AddTokenAuth(token)
			var ref api.Reference
			DecodeJSON(t, MakeRequest(t, req, http.StatusCreated), &ref)
			assert.Equal(t, moved, ref.Object.SHA)
			assert.Equal(t, "commit", ref.Object.Type)
			assert.Contains(t, ref.Object.URL, "/git/commits/"+moved)
		})

		t.Run("names", func(t *testing.T) {
			for _, ref := range []string{"tags/-cas", "tags/--force", "heads/-cas", "heads/cas/-part", "tags/cas/--exec=x", "tags/HEAD", "tags/refs/heads/cas", "heads/HEAD", "heads/refs/tags/cas"} {
				patch(t, token, ref, "", tip, http.StatusUnprocessableEntity)
				assert.Empty(t, refAt(t, ref), ref)
			}
			// a name another kind of ref has, or that can't exist next to a branch
			patch(t, token, "tags/master", "", tip, http.StatusUnprocessableEntity)
			assert.Empty(t, refAt(t, "tags/master"))
			patch(t, token, "heads/v1.1", "", tip, http.StatusUnprocessableEntity) // a tag of the fixture
			assert.Empty(t, refAt(t, "heads/v1.1"))
			patch(t, token, "heads/master/cas", "", tip, http.StatusUnprocessableEntity)
			assert.Empty(t, refAt(t, "heads/master/cas"))

			// a tag below a tag, or above one
			patch(t, token, "tags/cas-dir/leaf", "", tip, http.StatusCreated)
			for _, ref := range []string{"tags/v1.1/x", "tags/cas-dir", "tags/cas-dir/leaf/below"} {
				patch(t, token, ref, "", tip, http.StatusUnprocessableEntity)
				assert.Empty(t, refAt(t, ref), ref)
			}

			// as long as POST /branches and /tags allow
			patch(t, token, "heads/"+strings.Repeat("b", 100), "", tip, http.StatusCreated)
			for _, ref := range []string{"heads/" + strings.Repeat("c", 101), "tags/" + strings.Repeat("c", 101)} {
				patch(t, token, ref, "", tip, http.StatusUnprocessableEntity)
				assert.Empty(t, refAt(t, ref), ref)
			}
		})

		t.Run("a symbolic ref", func(t *testing.T) {
			symref := func(args ...string) {
				_, _, err := git.NewCommand(t.Context(), "symbolic-ref").AddDynamicArguments(args...).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
				require.NoError(t, err)
			}
			patch(t, token, "heads/cas-sym-target", "", parent, http.StatusCreated)
			symref("refs/heads/cas-sym", "refs/heads/cas-sym-target")
			symref("refs/heads/cas-sym-dangling", "refs/heads/cas-sym-missing")
			patch(t, token, "heads/cas-sym", parent, tip, http.StatusUnprocessableEntity)
			patch(t, token, "heads/cas-sym", parent, "", http.StatusUnprocessableEntity)
			patch(t, token, "heads/cas-sym-dangling", "", tip, http.StatusUnprocessableEntity)
			assert.Equal(t, parent, refAt(t, "heads/cas-sym-target"))
			assert.Empty(t, refAt(t, "heads/cas-sym-missing"))
			_, _, err := git.NewCommand(t.Context(), "symbolic-ref", "-d", "refs/heads/cas-sym").RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
			require.NoError(t, err)
			_, _, err = git.NewCommand(t.Context(), "symbolic-ref", "-d", "refs/heads/cas-sym-dangling").RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
			require.NoError(t, err)
		})

		t.Run("push rules", func(t *testing.T) {
			patch(t, token, "heads/cas-rule-move", "", parent, http.StatusCreated)
			setPRTitleRule(t, repo.ID, git_model.PushRule{BranchNameRegex: "^ok-", BannedFilePatterns: "readme.md"})
			defer setPRTitleRule(t, repo.ID, git_model.PushRule{})
			patch(t, token, "heads/cas-rule", "", parent, http.StatusForbidden)
			assert.Empty(t, refAt(t, "heads/cas-rule"))
			// the rule looks at commits no branch has yet
			patch(t, token, "heads/cas-rule-move", parent, newCommit(t, "changes README.md"), http.StatusForbidden)
			assert.Equal(t, parent, refAt(t, "heads/cas-rule-move"))
			patch(t, token, "heads/ok-cas-rule", "", parent, http.StatusCreated)
		})

		t.Run("the personal repository size lock", func(t *testing.T) {
			patch(t, token, "heads/cas-size", "", parent, http.StatusCreated)
			patch(t, token, "tags/cas-size-tag", "", parent, http.StatusCreated)
			_, err := db.GetEngine(t.Context()).Exec("UPDATE repository SET size = size + 1024 WHERE id = ?", repo.ID)
			require.NoError(t, err)
			defer resetPersonalRepoMode(t)
			lockPersonalRepos(t, repo.OwnerID, true)

			patch(t, token, "heads/cas-size-new", "", parent, http.StatusRequestEntityTooLarge)
			patch(t, token, "heads/cas-size", parent, tip, http.StatusRequestEntityTooLarge)
			assert.Empty(t, refAt(t, "heads/cas-size-new"))
			assert.Equal(t, parent, refAt(t, "heads/cas-size"))
			// a delete makes room
			patch(t, token, "tags/cas-size-tag", parent, "", http.StatusNoContent)
			patch(t, token, "heads/cas-size", parent, "", http.StatusNoContent)
		})

		t.Run("branch naming", func(t *testing.T) {
			require.NoError(t, branchworkflow.SetRepoModel(sys, repo, &repo_model.BranchingModel{RequireBranchType: true, ReleasePrefixes: []string{"release/"}}))
			defer func() { require.NoError(t, branchworkflow.SetRepoModel(sys, repo, nil)) }()
			patch(t, token, "heads/cas-untyped", "", tip, http.StatusUnprocessableEntity)
			assert.Empty(t, refAt(t, "heads/cas-untyped"))
			patch(t, token, "heads/release/9.9", "", tip, http.StatusCreated)
			// a move or delete of an existing branch and tags are not bound by the branch names
			patch(t, token, "heads/cas-audit", parent, tip, http.StatusOK)
			patch(t, token, "tags/cas-untyped", "", tip, http.StatusCreated)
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

			patch(t, token, "tags/cas-locked-0", "", parent, http.StatusCreated)
			require.NoError(t, git_model.InsertProtectedTag(sys, &git_model.ProtectedTag{RepoID: repo.ID, NamePattern: "cas-locked-*"}))
			patch(t, token, "tags/cas-locked-1", "", tip, http.StatusForbidden)
			assert.Empty(t, refAt(t, "tags/cas-locked-1"))
			// an existing protected tag is neither moved nor deleted
			patch(t, token, "tags/cas-locked-0", parent, tip, http.StatusForbidden)
			patch(t, token, "tags/cas-locked-0", parent, "", http.StatusForbidden)
			assert.Equal(t, parent, refAt(t, "tags/cas-locked-0"))
			// someone on the rule's allow-list may
			require.NoError(t, git_model.InsertProtectedTag(sys, &git_model.ProtectedTag{RepoID: repo.ID, NamePattern: "cas-allowed-*", AllowlistUserIDs: []int64{2}}))
			patch(t, token, "tags/cas-allowed-1", "", parent, http.StatusCreated)
			patch(t, token, "tags/cas-allowed-1", parent, "", http.StatusNoContent)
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
			require.NoError(t, git_model.UpdateProtectBranch(sys, repo, &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "cas-locked"}, git_model.WhitelistOptions{}))
			require.NoError(t, git_model.UpdateProtectBranch(sys, repo, &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "cas-ff", CanPush: true}, git_model.WhitelistOptions{}))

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
			branch, err := git_model.GetBranch(t.Context(), repo.ID, "cas-job")
			require.NoError(t, err)
			assert.EqualValues(t, user_model.ActionsUserID, branch.PusherID)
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

// Organization, project and repository tokens change refs only with write, only in what they cover, and are the
// recorded pusher; the repository is in a project.
func TestAPIGitRefCASOwnedTokens(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		sys := audit_model.WithSystem(db.DefaultContext, "test")
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		group, err := repo_model.CreateRepoGroup(sys, org3, "cas-proj", "")
		require.NoError(t, err)
		other, err := repo_model.CreateRepoGroup(sys, org3, "cas-other", "")
		require.NoError(t, err)
		leaf, err := repo_service.CreateRepository(sys, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2}), org3, repo_service.CreateRepoOptions{
			Name: "leaf", IsPrivate: true, Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID,
		})
		require.NoError(t, err)
		gitRepo, err := gitrepo.OpenRepository(t.Context(), leaf)
		require.NoError(t, err)
		defer gitRepo.Close()
		sha, err := gitRepo.GetBranchCommitID("main")
		require.NoError(t, err)

		patch := func(t *testing.T, token *auth_model.AccessToken, ref, oldSHA, newSHA string, status int) {
			t.Helper()
			req := NewRequestWithJSON(t, "PATCH", "/api/v1/repos/org3/cas-proj/leaf/-/git/refs/"+ref, &api.UpdateGitRefOption{OldSHA: oldSHA, NewSHA: newSHA}).AddTokenAuth(token.Token)
			MakeRequest(t, req, status)
		}
		exists := func(ref string) bool {
			_, err := gitRepo.GetRefCommitID("refs/" + ref)
			return err == nil
		}
		write, read := auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeReadRepository

		for name, owner := range map[string]struct {
			typ              auth_model.AccessTokenOwnerType
			ownerID, groupID int64
		}{
			"organization": {auth_model.AccessTokenOwnerOrg, org3.ID, 0},
			"project":      {auth_model.AccessTokenOwnerProject, org3.ID, group.ID},
			"repository":   {auth_model.AccessTokenOwnerRepo, leaf.ID, 0},
		} {
			t.Run(name, func(t *testing.T) {
				branch, tag := "heads/cas-"+name, "tags/cas-tag-"+name
				// without write the repository's code isn't there for a write, as for a job token; without the scope: 403
				for status, token := range map[int]*auth_model.AccessToken{
					http.StatusNotFound:  newOwnedAccessToken(t, owner.typ, owner.ownerID, owner.groupID, perm.AccessModeRead, write),
					http.StatusForbidden: newOwnedAccessToken(t, owner.typ, owner.ownerID, owner.groupID, perm.AccessModeWrite, read),
				} {
					patch(t, token, branch, "", sha, status)
					patch(t, token, tag, "", sha, status)
					patch(t, token, "heads/main", sha, "", status)
				}
				assert.False(t, exists(branch))
				assert.False(t, exists(tag))

				writer := newOwnedAccessToken(t, owner.typ, owner.ownerID, owner.groupID, perm.AccessModeWrite, write)
				since := auditSinceID(t)
				patch(t, writer, branch, "", sha, http.StatusCreated)
				patch(t, writer, tag, "", sha, http.StatusCreated)
				assert.True(t, exists(branch))
				assert.True(t, exists(tag))
				var recorded []string
				for _, e := range auditSince(t, since) {
					if strings.HasSuffix(e.Action, ".created") && e.RepoID == leaf.ID {
						recorded = append(recorded, e.Action)
						assert.Equal(t, user_model.AccessTokenBotID(writer.ID), e.ActorID)
						assert.Equal(t, writer.ID, e.CredentialID)
						assert.Equal(t, group.ID, e.GroupID)
					}
				}
				assert.Equal(t, []string{"repo.branch.created", "repo.tag.created"}, recorded)
				pushed, err := git_model.GetBranch(t.Context(), leaf.ID, "cas-"+name)
				require.NoError(t, err)
				assert.Equal(t, user_model.AccessTokenBotID(writer.ID), pushed.PusherID)
				patch(t, writer, branch, sha, "", http.StatusNoContent)
				patch(t, writer, tag, sha, "", http.StatusNoContent)
				assert.False(t, exists(branch))
			})
		}

		t.Run("a token of another project", func(t *testing.T) {
			foreign := newOwnedAccessToken(t, auth_model.AccessTokenOwnerProject, org3.ID, other.ID, perm.AccessModeWrite, write)
			patch(t, foreign, "heads/cas-foreign", "", sha, http.StatusNotFound)
			assert.False(t, exists("heads/cas-foreign"))
		})
	})
}
