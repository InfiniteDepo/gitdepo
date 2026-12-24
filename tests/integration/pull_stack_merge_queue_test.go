// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/perm"
	pull_model "forgejo.org/models/pull"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/gitrepo"
	repo_module "forgejo.org/modules/repository"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/timeutil"
	"forgejo.org/services/automerge"
	"forgejo.org/services/forms"
	"forgejo.org/services/mergequeue"
	notify_service "forgejo.org/services/notify"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A stack added to the merge queue: each pull request is queued after the one below it, keeps targeting its head
// branch until it merges, and is tested with only its own commits after a squash.
func TestPullStackMergeQueue(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		owner := forgery.CreateUser(t, nil)
		merger := forgery.CreateUser(t, nil)
		reader := forgery.CreateUser(t, nil)
		ownerSession := loginUser(t, owner.Name)
		ownerToken := getTokenForLoggedInUser(t, ownerSession, auth_model.AccessTokenScopeWriteRepository)
		mergerToken := getTokenForLoggedInUser(t, loginUser(t, merger.Name), auth_model.AccessTokenScopeWriteRepository)
		readerToken := getTokenForLoggedInUser(t, loginUser(t, reader.Name), auth_model.AccessTokenScopeWriteRepository)

		// a repository whose main requires the merge queue and the status check "ci"
		newRepo := func(t *testing.T) (*repo_model.Repository, APITestContext) {
			t.Helper()
			repo := forgery.CreateRepository(t, owner, &forgery.CreateRepositoryOptions{
				Files:         forgery.MapFS{"README.md": forgery.MapFile("stack")},
				Collaborators: map[*user_model.User]perm.AccessMode{merger: perm.AccessModeWrite, reader: perm.AccessModeRead},
			})
			ownerSession.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/settings/branches/edit", map[string]string{
				"rule_name":                     "main",
				"enable_push":                   "all",
				"enable_status_check":           "true",
				"status_check_contexts":         "ci",
				"require_merge_queue":           "true",
				"merge_queue_build_concurrency": "3",
				"merge_queue_max_group_size":    "3",
			}), http.StatusSeeOther)
			return repo, APITestContext{Session: ownerSession, Token: ownerToken, Username: owner.Name, Reponame: repo.Name}
		}
		// passCI sets "ci" to success on the head of each pull request
		passCI := func(t *testing.T, statusCtx APITestContext, repo *repo_model.Repository, prs ...*issues_model.PullRequest) []string {
			t.Helper()
			heads := stackHeads(t, repo, prs...)
			out := make([]string, len(heads))
			for i, h := range heads {
				setStatus(t, statusCtx, h.HeadCommitID, api.CommitStatusSuccess)
				out[i] = h.HeadCommitID
			}
			return out
		}
		addStack := func(t *testing.T, token string, repo *repo_model.Repository, style string, status int, prs ...*issues_model.PullRequest) *httptest.ResponseRecorder {
			t.Helper()
			opts := &api.AddStackToMergeQueueOption{Do: style}
			for _, h := range stackHeads(t, repo, prs...) {
				opts.PullRequests = append(opts.PullRequests, api.StackHeadOption{Number: h.Index, HeadSHA: h.HeadCommitID})
			}
			req := NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/%s/pulls/%d/stack/merge-queue", repo.FullName(), prs[len(prs)-1].Index), opts).AddTokenAuth(token)
			resp := MakeRequest(t, req, status)
			settleMergeQueues(t)
			return resp
		}
		entry := func(t *testing.T, pr *issues_model.PullRequest) *pull_model.MergeQueueEntry {
			t.Helper()
			e, err := pull_model.GetMergeQueueEntryByPullID(db.DefaultContext, pr.ID)
			require.NoError(t, err)
			return e
		}
		removed := func(t *testing.T, pr *issues_model.PullRequest) issues_model.AutoMergeInfo {
			t.Helper()
			var cs []*issues_model.Comment
			require.NoError(t, db.GetEngine(db.DefaultContext).Where("issue_id = ? AND `type` = ?", pr.IssueID, issues_model.CommentTypePRRemovedFromMergeQueue).Desc("id").Find(&cs))
			if len(cs) == 0 {
				return issues_model.AutoMergeInfo{}
			}
			return cs[0].AutoMergeInfo()
		}
		base := func(pr *issues_model.PullRequest) string {
			return unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID}).BaseBranch
		}
		branchFile := func(t *testing.T, repo *repo_model.Repository, branch, path string) string {
			t.Helper()
			gitRepo, err := gitrepo.OpenRepository(db.DefaultContext, repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			commit, err := gitRepo.GetBranchCommit(branch)
			require.NoError(t, err)
			content, err := commit.GetFileContent(path, 1024)
			require.NoError(t, err)
			return content
		}

		t.Run("Three pull requests", func(t *testing.T) {
			repo, statusCtx := newRepo(t)
			prs := addPullStack(t, owner, repo) // main <- a <- b <- c
			passCI(t, statusCtx, repo, prs...)

			resp := addStack(t, ownerToken, repo, "merge", http.StatusCreated, prs...)
			var list []*api.MergeQueueEntry
			DecodeJSON(t, resp, &list)
			require.Len(t, list, 3)
			for i, e := range list {
				assert.Equal(t, prs[i].Index, e.Number)
				assert.Equal(t, i+1, e.Position)
			}

			// in the queue's order, each built on the one ahead; the upper ones still target the one below
			ea, eb, ec := entry(t, prs[0]), entry(t, prs[1]), entry(t, prs[2])
			require.NotNil(t, ea)
			require.NotNil(t, eb)
			require.NotNil(t, ec)
			assert.Equal(t, prs[0].ID, eb.StackParentID)
			assert.Equal(t, prs[1].ID, ec.StackParentID)
			assert.Equal(t, pull_model.MergeQueueBuilding, ec.Status)
			assert.Equal(t, ea.TempCommitID, eb.BaseCommitID)
			assert.Equal(t, eb.TempCommitID, ec.BaseCommitID)
			assert.Equal(t, "a", base(prs[1]))
			assert.Equal(t, "b", base(prs[2]))

			// the page of the top one says it is queued and offers nothing more
			doc := stackPage(t, ownerSession, repo, prs[2])
			assert.Equal(t, "This pull request is in the merge queue of main. Its timeline shows when it merges, or why it left the queue.",
				strings.Join(strings.Fields(doc.Find("#merge-stack-queue").Text()), " "))
			assert.Zero(t, doc.Find("#merge-stack").Length())

			// a merges first; b then targets main and merges, then c
			setStatus(t, statusCtx, ea.TempCommitID, api.CommitStatusSuccess)
			assertMerged(t, true, prs[0])
			assertMerged(t, false, prs[1:]...)
			assert.Equal(t, "main", base(prs[1]))
			assert.Equal(t, "b", base(prs[2]))
			setStatus(t, statusCtx, eb.TempCommitID, api.CommitStatusSuccess)
			setStatus(t, statusCtx, ec.TempCommitID, api.CommitStatusSuccess)
			assertMerged(t, true, prs...)
			assert.Equal(t, "main", base(prs[2]))
			for _, f := range []string{"a", "b", "c"} {
				assert.Equal(t, f, branchFile(t, repo, "main", f+".txt"))
			}
			merged := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: prs[2].ID})
			assert.Equal(t, ec.TempCommitID, merged.MergedCommitID)
		})

		t.Run("Failure in the middle", func(t *testing.T) {
			repo, statusCtx := newRepo(t)
			prs := addPullStack(t, owner, repo)
			heads := passCI(t, statusCtx, repo, prs...)
			addStack(t, ownerToken, repo, "merge", http.StatusCreated, prs...)
			eb := entry(t, prs[1])
			require.NotNil(t, eb)

			// b's checks fail: b leaves, and c, stacked on it, leaves with it, without being built again first
			builds := &mergeGroupRecorder{}
			notify_service.RegisterNotifier(builds)
			defer notify_service.UnregisterNotifier(builds)
			setStatus(t, statusCtx, eb.TempCommitID, api.CommitStatusFailure)
			assert.Nil(t, entry(t, prs[1]))
			assert.Nil(t, entry(t, prs[2]))
			assert.NotContains(t, builds.get(), prs[2].ID)
			assert.Equal(t, mergequeue.ReasonChecksFailed, removed(t, prs[1]).Reason)
			info := removed(t, prs[2])
			assert.Equal(t, mergequeue.ReasonStackParent, info.Reason)
			assert.Equal(t, prs[1].Index, info.Parent)
			ea := entry(t, prs[0])
			require.NotNil(t, ea)

			// the timeline says why, with a link to the one below
			doc := stackPage(t, ownerSession, repo, prs[2])
			text := strings.Join(strings.Fields(doc.Find("#issue-comment-list, .timeline").Text()), " ")
			assert.Contains(t, text, fmt.Sprintf("The pull request below it in the stack left the merge queue without merging: #%d", prs[1].Index))

			// a still merges; b and c are left as they were, stacked
			setStatus(t, statusCtx, ea.TempCommitID, api.CommitStatusSuccess)
			assertMerged(t, true, prs[0])
			assertMerged(t, false, prs[1:]...)
			assert.Equal(t, "b", base(prs[2]))
			assert.Equal(t, []string{stackHeads(t, repo, prs[1])[0].HeadCommitID, stackHeads(t, repo, prs[2])[0].HeadCommitID}, heads[1:])

			// taking the middle one out by hand does the same
			repo2, statusCtx2 := newRepo(t)
			prs2 := addPullStack(t, owner, repo2)
			passCI(t, statusCtx2, repo2, prs2...)
			addStack(t, ownerToken, repo2, "merge", http.StatusCreated, prs2...)
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/repos/%s/pulls/%d/merge-queue", repo2.FullName(), prs2[1].Index)).AddTokenAuth(ownerToken), http.StatusNoContent)
			settleMergeQueues(t)
			assert.NotNil(t, entry(t, prs2[0]))
			assert.Nil(t, entry(t, prs2[2]))
			assert.Equal(t, mergequeue.ReasonStackParent, removed(t, prs2[2]).Reason)
		})

		t.Run("Direct merges are refused while queued", func(t *testing.T) {
			repo, statusCtx := newRepo(t)
			prs := addPullStack(t, owner, repo)
			passCI(t, statusCtx, repo, prs...)
			now := time.Now()
			defer timeutil.MockUnset()
			timeutil.MockSet(now)
			mergeURL := fmt.Sprintf("/api/v1/repos/%s/pulls/%d/merge", repo.FullName(), prs[2].Index)
			// a timed merge of c, scheduled before the stack joined the queue
			MakeRequest(t, NewRequestWithJSON(t, "POST", mergeURL, &forms.MergePullRequestForm{
				Do: "merge", MergeWhenChecksSucceed: true, ScheduledAfter: now.Add(time.Hour).Format(time.RFC3339),
			}).AddTokenAuth(ownerToken), http.StatusCreated)
			addStack(t, ownerToken, repo, "merge", http.StatusCreated, prs...)
			heads := stackHeads(t, repo, prs...)

			// c targets b, which has no queue rule: every merge of it outside the queue is refused all the same
			for _, form := range []*forms.MergePullRequestForm{
				{Do: "merge"},
				{Do: "merge", MergeWhenChecksSucceed: true},
				{Do: "manually-merged", MergeCommitID: heads[2].HeadCommitID},
			} {
				resp := MakeRequest(t, NewRequestWithJSON(t, "POST", mergeURL, form).AddTokenAuth(ownerToken), http.StatusMethodNotAllowed)
				assert.Contains(t, resp.Body.String(), "The pull request is in the merge queue of main; remove it first", form.Do)
			}
			resp := ownerSession.MakeRequest(t, NewRequestWithValues(t, "POST", fmt.Sprintf("%s/pulls/%d/merge", repo.Link(), prs[2].Index), map[string]string{
				"do":             "merge",
				"head_commit_id": heads[2].HeadCommitID,
			}), http.StatusBadRequest)
			assert.Contains(t, resp.Body.String(), "The pull request is in the merge queue: it merges only through the queue. Remove it from the queue first.")
			// adding it again is still the conflict it was
			addStack(t, ownerToken, repo, "merge", http.StatusConflict, prs...)

			// the timed merge comes due and is refused too
			timeutil.MockSet(now.Add(2 * time.Hour))
			require.NoError(t, automerge.StartDueScheduledAutoMerges(t.Context()))
			timeutil.MockSet(now)
			assertMerged(t, false, prs...)
			assert.Equal(t, "b", base(prs[2]))
			assert.NotNil(t, entry(t, prs[2]))
			assert.Equal(t, heads, stackHeads(t, repo, prs...))
		})

		t.Run("Parent merged outside the queue", func(t *testing.T) {
			for _, tc := range []struct {
				name, base string // where b is marked merged; its commit is never on main
			}{
				{"into the branch below it", "a"},
				{"into main without its commits", "main"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					repo, statusCtx := newRepo(t)
					prs := addPullStack(t, owner, repo)
					passCI(t, statusCtx, repo, prs...)
					addStack(t, ownerToken, repo, "merge", http.StatusCreated, prs...)
					eb := entry(t, prs[1])
					require.NotNil(t, eb)
					bHead := stackHeads(t, repo, prs[1])[0].HeadCommitID

					// b leaves the queue merged somewhere its commits don't reach main: c must not merge alone
					_, err := pull_model.DeleteMergeQueueEntry(db.DefaultContext, eb.ID)
					require.NoError(t, err)
					_, err = db.GetEngine(db.DefaultContext).Exec("UPDATE pull_request SET has_merged = ?, status = ?, merged_commit_id = ?, base_branch = ? WHERE id = ?",
						true, issues_model.PullRequestStatusManuallyMerged, bHead, tc.base, prs[1].ID)
					require.NoError(t, err)
					settleMergeQueues(t)

					assert.Nil(t, entry(t, prs[2]))
					info := removed(t, prs[2])
					assert.Equal(t, mergequeue.ReasonStackParent, info.Reason)
					assert.Equal(t, prs[1].Index, info.Parent)
					assert.Equal(t, "b", base(prs[2]))
					assertMerged(t, false, prs[2])
					assert.NotNil(t, entry(t, prs[0]))
				})
			}
		})

		t.Run("Squash merge of the base with a restack", func(t *testing.T) {
			repo, statusCtx := newRepo(t)
			// a adds f.txt in two commits, b changes it: once a is squashed, b's commits of a conflict (add/add)
			stackCommit(t, owner, repo, "main", "a", "create", "f.txt", "x")
			stackCommit(t, owner, repo, "a", "a", "update", "f.txt", "y")
			a := stackPull(t, owner, repo, "main", "a")
			stackCommit(t, owner, repo, "a", "b", "update", "f.txt", "z")
			b := stackPull(t, owner, repo, "a", "b")
			heads := passCI(t, statusCtx, repo, a, b)

			addStack(t, ownerToken, repo, "squash", http.StatusCreated, a, b)
			ea, eb := entry(t, a), entry(t, b)
			require.NotNil(t, ea)
			require.NotNil(t, eb, "b's build must not conflict: %+v", removed(t, b))
			assert.Equal(t, heads[0], eb.StackParentHead)

			// b's build has only b's own commit on top of a's squash
			gitRepo, err := gitrepo.OpenRepository(db.DefaultContext, repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			build, err := gitRepo.GetCommit(eb.TempCommitID)
			require.NoError(t, err)
			require.Equal(t, 1, build.ParentCount())
			parent, err := build.ParentID(0)
			require.NoError(t, err)
			assert.Equal(t, ea.TempCommitID, parent.String())
			content, err := build.GetFileContent("f.txt", 1024)
			require.NoError(t, err)
			assert.Equal(t, "z", content)

			setStatus(t, statusCtx, ea.TempCommitID, api.CommitStatusSuccess)
			setStatus(t, statusCtx, eb.TempCommitID, api.CommitStatusSuccess)
			assertMerged(t, true, a, b)
			assert.Equal(t, "z", branchFile(t, repo, "main", "f.txt"))
			// b's branch was never rewritten
			assert.Equal(t, heads[1], stackHeads(t, repo, b)[0].HeadCommitID)
		})

		t.Run("Permissions", func(t *testing.T) {
			repo, statusCtx := newRepo(t)
			prs := addPullStack(t, owner, repo)
			passCI(t, statusCtx, repo, prs...)

			// a reader may not merge, so may not add it
			addStack(t, readerToken, repo, "merge", http.StatusForbidden, prs...)
			for _, pr := range prs {
				assert.Nil(t, entry(t, pr))
			}
			// a stale list of the stack is refused, nothing is queued
			addStack(t, ownerToken, repo, "merge", http.StatusConflict, prs[1:]...)
			for _, pr := range prs {
				assert.Nil(t, entry(t, pr))
			}
			// fast-forward only can't be queued
			addStack(t, ownerToken, repo, "fast-forward-only", http.StatusUnprocessableEntity, prs...)

			// a writer adds it; once the writer may no longer merge, the next pass takes the whole stack out
			addStack(t, mergerToken, repo, "merge", http.StatusCreated, prs...)
			for _, pr := range prs {
				require.NotNil(t, entry(t, pr))
				assert.Equal(t, merger.ID, entry(t, pr).EnqueuedByID)
			}
			require.NoError(t, repo_module.ChangeCollaborationAccessMode(db.DefaultContext, repo, merger.ID, perm.AccessModeRead))
			settleMergeQueues(t)
			for _, pr := range prs {
				assert.Nil(t, entry(t, pr))
			}
			// each entry is checked again for itself, the upper ones against the rules of main
			for _, pr := range prs {
				assert.Equal(t, mergequeue.ReasonPermission, removed(t, pr).Reason)
			}
			assertMerged(t, false, prs...)

			// the branch rule's merge allow-list applies to the upper ones as on the base branch, although they target
			// the branch of the one below
			pb, err := git_model.GetFirstMatchProtectedBranchRule(db.DefaultContext, repo.ID, "main")
			require.NoError(t, err)
			pb.EnableMergeWhitelist = true
			pb.MergeWhitelistUserIDs = []int64{owner.ID}
			_, err = db.GetEngine(db.DefaultContext).ID(pb.ID).Cols("enable_merge_whitelist", "merge_whitelist_user_i_ds").Update(pb)
			require.NoError(t, err)
			require.NoError(t, repo_module.ChangeCollaborationAccessMode(db.DefaultContext, repo, merger.ID, perm.AccessModeWrite))
			addStack(t, mergerToken, repo, "merge", http.StatusForbidden, prs...)
			for _, pr := range prs {
				assert.Nil(t, entry(t, pr))
			}
		})
	})
}

// mergeGroupRecorder records the pull requests the merge queue built
type mergeGroupRecorder struct {
	notify_service.NullNotifier
	mu    sync.Mutex
	pulls []int64
}

func (n *mergeGroupRecorder) MergeGroupChecksRequested(_ context.Context, _ *user_model.User, _ *repo_model.Repository, e *pull_model.MergeQueueEntry) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.pulls = append(n.pulls, e.PullID)
}

func (n *mergeGroupRecorder) get() []int64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.pulls)
}
