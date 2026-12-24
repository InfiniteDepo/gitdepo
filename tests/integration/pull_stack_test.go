// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.org/models"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/process"
	api "forgejo.org/modules/structs"
	notify_service "forgejo.org/services/notify"
	pull_service "forgejo.org/services/pull"
	commitstatus_service "forgejo.org/services/repository/commitstatus"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stackCommit commits content to path on newBranch, created from oldBranch when they differ.
func stackCommit(t *testing.T, user *user_model.User, repo *repo_model.Repository, oldBranch, newBranch, operation, path, content string) {
	t.Helper()
	gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
	require.NoError(t, err)
	lastCommitID, err := gitRepo.GetBranchCommitID(oldBranch)
	gitRepo.Close()
	require.NoError(t, err)
	_, err = files_service.ChangeRepoFiles(git.DefaultContext, repo, user, &files_service.ChangeRepoFilesOptions{
		Files:        []*files_service.ChangeRepoFile{{Operation: operation, TreePath: path, ContentReader: strings.NewReader(content)}},
		Message:      "change " + path,
		OldBranch:    oldBranch,
		NewBranch:    newBranch,
		LastCommitID: lastCommitID,
		Author:       &files_service.IdentityOptions{Name: user.Name, Email: user.Email},
		Committer:    &files_service.IdentityOptions{Name: user.Name, Email: user.Email},
		Dates:        &files_service.CommitDateOptions{Author: time.Now(), Committer: time.Now()},
	})
	require.NoError(t, err)
}

func stackPull(t *testing.T, user *user_model.User, repo *repo_model.Repository, base, head string) *issues_model.PullRequest {
	t.Helper()
	issue := &issues_model.Issue{RepoID: repo.ID, Title: "stack " + head, PosterID: user.ID, Poster: user, IsPull: true}
	pr := &issues_model.PullRequest{
		HeadRepoID: repo.ID,
		BaseRepoID: repo.ID,
		HeadBranch: head,
		BaseBranch: base,
		HeadRepo:   repo,
		BaseRepo:   repo,
		Type:       issues_model.PullRequestGitea,
	}
	require.NoError(t, pull_service.NewPullRequest(git.DefaultContext, repo, issue, nil, nil, pr, nil))
	return pr
}

// newPullStack creates the stack main <- a <- b <- c, each branch adding its own file.
func newPullStack(t *testing.T, user *user_model.User, collaborators map[*user_model.User]perm.AccessMode) (*repo_model.Repository, []*issues_model.PullRequest) {
	t.Helper()
	repo := forgery.CreateRepository(t, user, &forgery.CreateRepositoryOptions{
		Files:         forgery.MapFS{"README.md": forgery.MapFile("stack")},
		Collaborators: collaborators,
	})
	return repo, addPullStack(t, user, repo)
}

// addPullStack creates the stack main <- a <- b <- c in repo, each branch adding its own file.
func addPullStack(t *testing.T, user *user_model.User, repo *repo_model.Repository) []*issues_model.PullRequest {
	t.Helper()
	prs := make([]*issues_model.PullRequest, 0, 3)
	base := "main"
	for _, head := range []string{"a", "b", "c"} {
		stackCommit(t, user, repo, base, head, "create", head+".txt", head)
		prs = append(prs, stackPull(t, user, repo, base, head))
		base = head
	}
	return prs
}

func stackHeads(t *testing.T, repo *repo_model.Repository, prs ...*issues_model.PullRequest) []pull_service.StackHead {
	t.Helper()
	gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
	require.NoError(t, err)
	defer gitRepo.Close()
	heads := make([]pull_service.StackHead, len(prs))
	for i, pr := range prs {
		sha, err := gitRepo.GetRefCommitID(pr.GetGitRefName())
		require.NoError(t, err)
		heads[i] = pull_service.StackHead{Index: pr.Index, HeadCommitID: sha}
	}
	return heads
}

func mergeStack(t *testing.T, doer *user_model.User, repo *repo_model.Repository, top *issues_model.PullRequest, style repo_model.MergeStyle, heads []pull_service.StackHead) ([]int64, error) {
	t.Helper()
	permission, err := access_model.GetUserRepoPermission(db.DefaultContext, repo, doer)
	require.NoError(t, err)
	top = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: top.ID})
	return pull_service.MergeStack(db.DefaultContext, doer, &permission, top, style, heads)
}

func assertMerged(t *testing.T, merged bool, prs ...*issues_model.PullRequest) {
	t.Helper()
	for _, pr := range prs {
		pr = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
		assert.Equal(t, merged, pr.HasMerged, "pull request #%d", pr.Index)
	}
}

func indexes(prs ...*issues_model.PullRequest) []int64 {
	out := make([]int64, len(prs))
	for i, pr := range prs {
		out[i] = pr.Index
	}
	return out
}

func requireStackMergeError(t *testing.T, err error, index int64) error {
	t.Helper()
	var stackErr pull_service.ErrStackMerge
	require.ErrorAs(t, err, &stackErr)
	assert.Equal(t, index, stackErr.Index)
	return stackErr.Err
}

// retargetRecorder records the old target branch of the notified pull requests by index.
type retargetRecorder struct {
	notify_service.NullNotifier
	mu  sync.Mutex
	old map[int64]string
}

func (n *retargetRecorder) PullRequestChangeTargetBranch(_ context.Context, _ *user_model.User, pr *issues_model.PullRequest, oldBranch string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.old == nil {
		n.old = map[int64]string{}
	}
	n.old[pr.Index] = oldBranch
}

func (n *retargetRecorder) get() map[int64]string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return maps.Clone(n.old)
}

// approvePull submits an approval of reviewer for the current head of pr.
func approvePull(t *testing.T, repo *repo_model.Repository, pr *issues_model.PullRequest, reviewer *user_model.User) *issues_model.Review {
	t.Helper()
	gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
	require.NoError(t, err)
	defer gitRepo.Close()
	sha, err := gitRepo.GetRefCommitID(pr.GetGitRefName())
	require.NoError(t, err)
	pr = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
	require.NoError(t, pr.LoadIssue(db.DefaultContext))
	review, _, err := pull_service.SubmitReview(db.DefaultContext, reviewer, gitRepo, pr.Issue, issues_model.ReviewTypeApprove, "", sha, nil)
	require.NoError(t, err)
	return review
}

// commentPull submits a comment review of reviewer for the current head of pr.
func commentPull(t *testing.T, repo *repo_model.Repository, pr *issues_model.PullRequest, reviewer *user_model.User, content string) *issues_model.Review {
	t.Helper()
	gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
	require.NoError(t, err)
	defer gitRepo.Close()
	sha, err := gitRepo.GetRefCommitID(pr.GetGitRefName())
	require.NoError(t, err)
	pr = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
	require.NoError(t, pr.LoadIssue(db.DefaultContext))
	review, _, err := pull_service.SubmitReview(db.DefaultContext, reviewer, gitRepo, pr.Issue, issues_model.ReviewTypeComment, content, sha, nil)
	require.NoError(t, err)
	return review
}

// waitChecked waits until the check queued by a push to the head of pr is done.
func waitChecked(t *testing.T, prs ...*issues_model.PullRequest) {
	t.Helper()
	assert.Eventually(t, func() bool {
		for _, pr := range prs {
			pr, err := issues_model.GetPullRequestByID(db.DefaultContext, pr.ID)
			if err != nil || pr.Status == issues_model.PullRequestStatusChecking {
				return false
			}
		}
		return true
	}, 10*time.Second, 50*time.Millisecond)
}

// waitPullSynced waits until the pull request refs of prs point at their head branches and no test task started by a
// push is running, so what the push changed on their reviews is done.
func waitPullSynced(t *testing.T, repo *repo_model.Repository, prs ...*issues_model.PullRequest) {
	t.Helper()
	gitRepo, err := gitrepo.OpenRepository(db.DefaultContext, repo)
	require.NoError(t, err)
	defer gitRepo.Close()
	assert.Eventually(t, func() bool {
		for _, pr := range prs {
			head, err := gitRepo.GetRefCommitID(pr.GetGitRefName())
			if err != nil {
				return false
			}
			if branch, err := gitRepo.GetBranchCommitID(pr.HeadBranch); err != nil || branch != head {
				return false
			}
		}
		processes, _ := process.GetManager().Processes(true, true)
		for _, p := range processes {
			if strings.HasPrefix(p.Description, "AddTestPullRequestTask") {
				return false
			}
		}
		return true
	}, 10*time.Second, 50*time.Millisecond)
	waitChecked(t, prs...)
}

func TestPullStack(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

		t.Run("API", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			stackCommit(t, user2, repo, "main", "alone", "create", "alone.txt", "alone")
			alone := stackPull(t, user2, repo, "main", "alone")
			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE issue SET name = ? WHERE id = ?", "WIP: stack c", prs[2].IssueID)
			require.NoError(t, err)
			heads := stackHeads(t, repo, prs...)
			require.NoError(t, commitstatus_service.CreateCommitStatus(db.DefaultContext, repo, user2, heads[1].HeadCommitID,
				&git_model.CommitStatus{State: api.CommitStatusFailure, Context: "ci"}))

			token := getUserToken(t, user2.Name, auth_model.AccessTokenScopeReadRepository)
			getStack := func(pr *issues_model.PullRequest) *api.PullRequestStack {
				req := NewRequestf(t, "GET", "/api/v1/repos/%s/%s/pulls/%d/stack", repo.OwnerName, repo.Name, pr.Index).AddTokenAuth(token)
				resp := MakeRequest(t, req, http.StatusOK)
				stack := &api.PullRequestStack{}
				DecodeJSON(t, resp, stack)
				return stack
			}

			stack := getStack(prs[1])
			assert.Equal(t, "main", stack.BaseBranch)
			assert.False(t, stack.Truncated)
			require.Len(t, stack.PullRequests, 3)
			for i, sp := range stack.PullRequests {
				assert.Equal(t, prs[i].Index, sp.Number)
				assert.Equal(t, i, sp.Depth)
				assert.Equal(t, prs[i].HeadBranch, sp.HeadBranch)
				assert.Equal(t, prs[i].BaseBranch, sp.BaseBranch)
				assert.Equal(t, i == 1, sp.Current)
				assert.Equal(t, i == 2, sp.Draft)
				assert.Equal(t, "pending", sp.ReviewState)
				assert.Equal(t, fmt.Sprintf("%s/pulls/%d", repo.HTMLURL(), prs[i].Index), sp.HTMLURL)
			}
			assert.EqualValues(t, 0, stack.PullRequests[0].ParentNumber)
			assert.Equal(t, prs[0].Index, stack.PullRequests[1].ParentNumber)
			assert.Equal(t, prs[1].Index, stack.PullRequests[2].ParentNumber)
			assert.Equal(t, "stack a", stack.PullRequests[0].Title)
			assert.Empty(t, stack.PullRequests[0].CheckState)
			assert.Equal(t, api.CommitStatusFailure, stack.PullRequests[1].CheckState)

			stack = getStack(alone)
			assert.Empty(t, stack.BaseBranch)
			assert.NotNil(t, stack.PullRequests)
			assert.Empty(t, stack.PullRequests)

			req := NewRequestf(t, "GET", "/api/v1/repos/%s/%s/pulls/%d/stack", repo.OwnerName, repo.Name, 999).AddTokenAuth(token)
			MakeRequest(t, req, http.StatusNotFound)
		})

		t.Run("MergeAll", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			merged, err := mergeStack(t, user2, repo, prs[2], repo_model.MergeStyleMerge, stackHeads(t, repo, prs...))
			require.NoError(t, err)
			assert.Equal(t, indexes(prs...), merged)
			assertMerged(t, true, prs...)
			for _, pr := range prs {
				pr = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
				assert.Equal(t, "main", pr.BaseBranch)
			}

			gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			commit, err := gitRepo.GetBranchCommit("main")
			require.NoError(t, err)
			for _, f := range []string{"a.txt", "b.txt", "c.txt"} {
				has, err := commit.HasFile(f)
				require.NoError(t, err)
				assert.True(t, has, f)
			}
		})

		t.Run("PartOfStack", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			merged, err := mergeStack(t, user2, repo, prs[1], repo_model.MergeStyleRebase, stackHeads(t, repo, prs[:2]...))
			require.NoError(t, err)
			assert.Equal(t, indexes(prs[:2]...), merged)
			assertMerged(t, true, prs[:2]...)
			assertMerged(t, false, prs[2])
			// nothing is left based on the merged branch
			assert.Equal(t, "main", unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: prs[2].ID}).BaseBranch)
		})

		t.Run("Checking", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			waitChecked(t, prs...)
			// a check that is still queued runs when the merge needs it
			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE pull_request SET status = ? WHERE id IN (?, ?)", issues_model.PullRequestStatusChecking, prs[1].ID, prs[2].ID)
			require.NoError(t, err)
			merged, err := mergeStack(t, user2, repo, prs[2], repo_model.MergeStyleMerge, stackHeads(t, repo, prs...))
			require.NoError(t, err)
			assert.Equal(t, indexes(prs...), merged)
		})

		t.Run("FailingCheck", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, &git_model.ProtectedBranch{
				RepoID:              repo.ID,
				RuleName:            "main",
				EnableStatusCheck:   true,
				StatusCheckContexts: []string{"ci"},
			}, git_model.WhitelistOptions{}))
			heads := stackHeads(t, repo, prs...)
			for i, state := range []api.CommitStatusState{api.CommitStatusSuccess, api.CommitStatusFailure, api.CommitStatusSuccess} {
				require.NoError(t, commitstatus_service.CreateCommitStatus(db.DefaultContext, repo, user2, heads[i].HeadCommitID,
					&git_model.CommitStatus{State: state, Context: "ci"}))
			}

			// every pull request is checked against main before anything is merged
			merged, err := mergeStack(t, user2, repo, prs[2], repo_model.MergeStyleMerge, heads)
			assert.Empty(t, merged)
			assert.True(t, models.IsErrDisallowedToMerge(requireStackMergeError(t, err, prs[1].Index)))
			assertMerged(t, false, prs...)
		})

		t.Run("PushToTop", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			heads := stackHeads(t, repo, prs...)
			stackCommit(t, user2, repo, "c", "c", "update", "c.txt", "pushed later")
			// the push starts a check of the pull request; the merge checks refuse while it runs
			assert.Eventually(t, func() bool {
				pr, err := issues_model.GetPullRequestByID(db.DefaultContext, prs[2].ID)
				return err == nil && pr.Status != issues_model.PullRequestStatusChecking
			}, 10*time.Second, 50*time.Millisecond)

			// every head is checked before anything is merged
			merged, err := mergeStack(t, user2, repo, prs[2], repo_model.MergeStyleMerge, heads)
			assert.Empty(t, merged)
			assert.True(t, models.IsErrSHADoesNotMatch(requireStackMergeError(t, err, prs[2].Index)))
			assertMerged(t, false, prs...)
		})

		t.Run("PushToMiddle", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			heads := stackHeads(t, repo, prs...)
			stackCommit(t, user2, repo, "b", "b", "update", "b.txt", "pushed later")
			assert.Eventually(t, func() bool {
				return stackHeads(t, repo, prs[1])[0].HeadCommitID != heads[1].HeadCommitID
			}, 10*time.Second, 50*time.Millisecond)
			waitChecked(t, prs...)

			merged, err := mergeStack(t, user2, repo, prs[2], repo_model.MergeStyleMerge, heads)
			assert.Empty(t, merged)
			assert.True(t, models.IsErrSHADoesNotMatch(requireStackMergeError(t, err, prs[1].Index)))
			assertMerged(t, false, prs...)
		})

		t.Run("TitleRule", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			// refuse mode: a retarget to main is refused for a title that does not match
			require.NoError(t, git_model.UpsertPushRule(t.Context(), &git_model.PushRule{RepoID: repo.ID, PRTitleRegex: `^OK`, PRTitleBranches: "main"}))
			merged, err := mergeStack(t, user2, repo, prs[2], repo_model.MergeStyleMerge, stackHeads(t, repo, prs...))
			assert.Empty(t, merged)
			assert.True(t, git_model.IsErrPRTitleRule(requireStackMergeError(t, err, prs[1].Index)))
			assertMerged(t, false, prs...)
		})

		t.Run("ApprovalsOnBase", func(t *testing.T) {
			approver := forgery.CreateUser(t, nil)
			writer := forgery.CreateUser(t, nil)
			repo, prs := newPullStack(t, user2, map[*user_model.User]perm.AccessMode{approver: perm.AccessModeWrite, writer: perm.AccessModeWrite})
			require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, &git_model.ProtectedBranch{
				RepoID:                   repo.ID,
				RuleName:                 "main",
				RequiredApprovals:        1,
				EnableApprovalsWhitelist: true,
			}, git_model.WhitelistOptions{ApprovalsUserIDs: []int64{approver.ID}}))
			approvePull(t, repo, prs[0], approver)
			// a and b have no rule: anyone with write access reviews officially, but not on main
			reviews := []*issues_model.Review{approvePull(t, repo, prs[1], writer), approvePull(t, repo, prs[2], writer)}
			assert.True(t, reviews[0].Official)
			assert.True(t, reviews[1].Official)

			merged, err := mergeStack(t, user2, repo, prs[2], repo_model.MergeStyleMerge, stackHeads(t, repo, prs...))
			assert.Empty(t, merged)
			assert.True(t, models.IsErrDisallowedToMerge(requireStackMergeError(t, err, prs[1].Index)))
			assertMerged(t, false, prs...)
			// the check leaves the reviews as they were
			for _, r := range reviews {
				assert.True(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: r.ID}).Official)
			}
		})

		t.Run("Notified", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			n := &retargetRecorder{}
			notify_service.RegisterNotifier(n)
			defer notify_service.UnregisterNotifier(n)
			_, err := mergeStack(t, user2, repo, prs[1], repo_model.MergeStyleMerge, stackHeads(t, repo, prs[:2]...))
			require.NoError(t, err)
			// the second one is retargeted by the merge, the third one as a child of the last merged
			assert.Equal(t, map[int64]string{prs[1].Index: "a", prs[2].Index: "b"}, n.get())
		})

		t.Run("SameHeadOnBase", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			// b already has a pull request to main: the retarget would be refused, so nothing is merged
			stackPull(t, user2, repo, "main", "b")
			merged, err := mergeStack(t, user2, repo, prs[1], repo_model.MergeStyleMerge, stackHeads(t, repo, prs[:2]...))
			assert.Empty(t, merged)
			assert.True(t, issues_model.IsErrPullRequestAlreadyExists(requireStackMergeError(t, err, prs[1].Index)))
			assertMerged(t, false, prs...)
		})

		t.Run("BaseIsHead", func(t *testing.T) {
			repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
				Files: forgery.MapFS{"README.md": forgery.MapFile("stack")},
			})
			stackCommit(t, user2, repo, "main", "a", "create", "a.txt", "a")
			stackCommit(t, user2, repo, "main", "b", "create", "b.txt", "b")
			// two pull requests pointing at each other
			p1 := stackPull(t, user2, repo, "b", "a")
			p2 := stackPull(t, user2, repo, "a", "b")
			merged, err := mergeStack(t, user2, repo, p1, repo_model.MergeStyleMerge, stackHeads(t, repo, p2, p1))
			assert.Empty(t, merged)
			require.Error(t, requireStackMergeError(t, err, p1.Index))
			assertMerged(t, false, p1, p2)
		})

		t.Run("NotAllowed", func(t *testing.T) {
			reader := forgery.CreateUser(t, nil)
			repo, prs := newPullStack(t, user2, map[*user_model.User]perm.AccessMode{reader: perm.AccessModeRead})
			merged, err := mergeStack(t, reader, repo, prs[2], repo_model.MergeStyleMerge, stackHeads(t, repo, prs...))
			assert.Empty(t, merged)
			require.ErrorIs(t, requireStackMergeError(t, err, prs[0].Index), pull_service.ErrUserNotAllowedToMerge)
			assertMerged(t, false, prs...)
		})

		t.Run("Changed", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			heads := stackHeads(t, repo, prs...)
			for _, expected := range [][]pull_service.StackHead{
				heads[1:],
				{heads[0], heads[2], heads[1]},
				{heads[0], heads[1], {Index: heads[2].Index}},
				append(heads[:3:3], heads[0]),
			} {
				merged, err := mergeStack(t, user2, repo, prs[2], repo_model.MergeStyleMerge, expected)
				assert.Empty(t, merged)
				require.ErrorIs(t, err, pull_service.ErrStackChanged)
			}
			assertMerged(t, false, prs...)
		})

		t.Run("Concurrent", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			heads := stackHeads(t, repo, prs...)
			permission, err := access_model.GetUserRepoPermission(db.DefaultContext, repo, user2)
			require.NoError(t, err)

			var wg sync.WaitGroup
			merged := make([][]int64, 2)
			errs := make([]error, 2)
			for i := range 2 {
				top := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: prs[2].ID})
				wg.Go(func() {
					merged[i], errs[i] = pull_service.MergeStack(db.DefaultContext, user2, &permission, top, repo_model.MergeStyleMerge, heads)
				})
			}
			wg.Wait()

			// one call merges the stack, the other one merges nothing
			winner := 0
			if errs[0] != nil {
				winner = 1
			}
			require.NoError(t, errs[winner])
			assert.Equal(t, indexes(prs...), merged[winner])
			loser := errs[1-winner]
			assert.Empty(t, merged[1-winner])
			assert.True(t, errors.Is(loser, pull_service.ErrStackChanged) || errors.Is(loser, pull_service.ErrHasMerged), "%v", loser)
			assertMerged(t, true, prs...)
		})

		t.Run("SquashConflict", func(t *testing.T) {
			repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
				Files: forgery.MapFS{"f.txt": forgery.MapFile("one\n")},
			})
			stackCommit(t, user2, repo, "main", "a", "update", "f.txt", "one\ntwo\n")
			stackCommit(t, user2, repo, "a", "a", "update", "f.txt", "one\ntwo\nthree\n")
			a := stackPull(t, user2, repo, "main", "a")
			stackCommit(t, user2, repo, "a", "b", "update", "f.txt", "one\nTWO\nthree\n")
			b := stackPull(t, user2, repo, "a", "b")

			// the squashed commit of a is no ancestor of b: b conflicts with main after the retarget, so its own commit
			// is restacked onto main and the merge stops there (see TestPullRestack)
			merged, err := mergeStack(t, user2, repo, b, repo_model.MergeStyleSquash, stackHeads(t, repo, a, b))
			assert.Equal(t, indexes(a), merged)
			require.ErrorIs(t, requireStackMergeError(t, err, b.Index), pull_service.ErrStackRestacked)
			assertMerged(t, true, a)
			assertMerged(t, false, b)
			b = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: b.ID})
			assert.Equal(t, "main", b.BaseBranch)
			waitPullSynced(t, repo, b)
			waitChecked(t, b)
			b = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: b.ID})
			assert.Equal(t, issues_model.PullRequestStatusMergeable, b.Status)
		})
	})
}

func TestPullRetargetOfficialReview(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		writer := forgery.CreateUser(t, nil)
		approver := forgery.CreateUser(t, nil)
		repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
			Files:         forgery.MapFS{"README.md": forgery.MapFile("stack")},
			Collaborators: map[*user_model.User]perm.AccessMode{writer: perm.AccessModeWrite, approver: perm.AccessModeWrite},
		})
		stackCommit(t, user2, repo, "main", "a", "create", "a.txt", "a")
		stackCommit(t, user2, repo, "a", "b", "create", "b.txt", "b")
		pr := stackPull(t, user2, repo, "a", "b")
		require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, &git_model.ProtectedBranch{
			RepoID:                   repo.ID,
			RuleName:                 "main",
			RequiredApprovals:        1,
			EnableApprovalsWhitelist: true,
		}, git_model.WhitelistOptions{ApprovalsUserIDs: []int64{approver.ID}}))

		gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
		require.NoError(t, err)
		defer gitRepo.Close()
		sha, err := gitRepo.GetRefCommitID(pr.GetGitRefName())
		require.NoError(t, err)
		pr = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
		require.NoError(t, pr.LoadIssue(db.DefaultContext))
		reviews := map[*user_model.User]*issues_model.Review{}
		for _, reviewer := range []*user_model.User{writer, approver} {
			review, _, err := pull_service.SubmitReview(db.DefaultContext, reviewer, gitRepo, pr.Issue, issues_model.ReviewTypeApprove, "", sha, nil)
			require.NoError(t, err)
			// a has no rule: anyone with write access makes official reviews
			assert.True(t, review.Official)
			reviews[reviewer] = review
		}

		pr.Issue.Repo = repo
		require.NoError(t, pull_service.ChangeTargetBranch(db.DefaultContext, pr, user2, "main"))

		assert.False(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: reviews[writer].ID}).Official)
		assert.True(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: reviews[approver].ID}).Official)
		rule, err := git_model.GetFirstMatchProtectedBranchRule(db.DefaultContext, repo.ID, "main")
		require.NoError(t, err)
		pr = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
		assert.EqualValues(t, 1, issues_model.GetGrantedApprovalsCount(db.DefaultContext, rule, pr))

		// never raised again when the target branch changes back
		require.NoError(t, pr.LoadIssue(db.DefaultContext))
		pr.Issue.Repo = repo
		require.NoError(t, pull_service.ChangeTargetBranch(db.DefaultContext, pr, user2, "a"))
		assert.False(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: reviews[writer].ID}).Official)
	})
}

// forcePushBranch points branch at a new commit made from main with the given file and queues the checks of the pull
// requests like the push hook does, synchronously.
func forcePushBranch(t *testing.T, user *user_model.User, repo *repo_model.Repository, branch, tmpBranch, path, content string) {
	t.Helper()
	gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
	require.NoError(t, err)
	defer gitRepo.Close()
	oldID, err := gitRepo.GetBranchCommitID(branch)
	require.NoError(t, err)
	stackCommit(t, user, repo, "main", tmpBranch, "create", path, content)
	newID, err := gitRepo.GetBranchCommitID(tmpBranch)
	require.NoError(t, err)
	_, _, err = git.NewCommand(t.Context(), "update-ref").AddDynamicArguments("refs/heads/"+branch, newID).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
	require.NoError(t, err)
	pull_service.TestPullRequest(t.Context(), user, repo.ID, time.Now().UnixNano(), branch, true, oldID, newID)
}

func TestPullStackStaleReviews(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		isStale := func(r *issues_model.Review) bool {
			return unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: r.ID}).Stale
		}
		// main <- a (a.txt, evil.txt) <- b (b.txt), approved by an approver of main
		setup := func(t *testing.T, dismissOnA bool) (*repo_model.Repository, []*issues_model.PullRequest, *user_model.User, *issues_model.Review) {
			approver := forgery.CreateUser(t, nil)
			repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
				Files:         forgery.MapFS{"README.md": forgery.MapFile("stack")},
				Collaborators: map[*user_model.User]perm.AccessMode{approver: perm.AccessModeWrite},
			})
			stackCommit(t, user2, repo, "main", "a", "create", "a.txt", "a")
			stackCommit(t, user2, repo, "a", "a", "create", "evil.txt", "evil")
			stackCommit(t, user2, repo, "a", "b", "create", "b.txt", "b")
			a := stackPull(t, user2, repo, "main", "a")
			b := stackPull(t, user2, repo, "a", "b")
			require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, &git_model.ProtectedBranch{
				RepoID:                   repo.ID,
				RuleName:                 "main",
				RequiredApprovals:        1,
				EnableApprovalsWhitelist: true,
				IgnoreStaleApprovals:     true,
			}, git_model.WhitelistOptions{ApprovalsUserIDs: []int64{approver.ID}}))
			if dismissOnA {
				require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, &git_model.ProtectedBranch{
					RepoID:                repo.ID,
					RuleName:              "a",
					DismissStaleApprovals: true,
				}, git_model.WhitelistOptions{}))
			}
			waitChecked(t, a, b)
			review := approvePull(t, repo, b, approver)
			assert.False(t, isStale(review))
			return repo, []*issues_model.PullRequest{a, b}, approver, review
		}

		t.Run("BaseForcePushed", func(t *testing.T) {
			repo, prs, approver, review := setup(t, false)
			forcePushBranch(t, user2, repo, "a", "a-new", "a.txt", "a")
			assert.True(t, isStale(review))
			assert.False(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: review.ID}).Dismissed)

			// a is approved again at its new head, b only has the stale approval
			waitChecked(t, prs...)
			approvePull(t, repo, prs[0], approver)
			merged, err := mergeStack(t, user2, repo, prs[1], repo_model.MergeStyleMerge, stackHeads(t, repo, prs...))
			assert.Empty(t, merged)
			innerErr := requireStackMergeError(t, err, prs[1].Index)
			assert.True(t, models.IsErrDisallowedToMerge(innerErr), "%v", innerErr)
			assertMerged(t, false, prs...)
		})

		t.Run("BaseForcePushedDismiss", func(t *testing.T) {
			repo, _, _, review := setup(t, true)
			forcePushBranch(t, user2, repo, "a", "a-new", "a.txt", "a")
			r := unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: review.ID})
			assert.True(t, r.Stale)
			assert.True(t, r.Dismissed)
		})

		t.Run("BaseMovedForward", func(t *testing.T) {
			repo, _, _, review := setup(t, false)
			gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			oldID, err := gitRepo.GetBranchCommitID("a")
			require.NoError(t, err)
			stackCommit(t, user2, repo, "a", "a", "create", "more.txt", "more")
			newID, err := gitRepo.GetBranchCommitID("a")
			require.NoError(t, err)
			pull_service.TestPullRequest(t.Context(), user2, repo.ID, time.Now().UnixNano(), "a", true, oldID, newID)
			r := unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: review.ID})
			assert.False(t, r.Stale)
			assert.False(t, r.Dismissed)
		})

		t.Run("Retarget", func(t *testing.T) {
			repo, prs, _, review := setup(t, false)
			b := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: prs[1].ID})
			require.NoError(t, b.LoadIssue(db.DefaultContext))
			b.Issue.Repo = repo
			// main lacks the commits of a: the pull request now contributes them
			require.NoError(t, pull_service.ChangeTargetBranch(db.DefaultContext, b, user2, "main"))
			assert.True(t, isStale(review))
		})

		t.Run("MergedParentKeepsApprovals", func(t *testing.T) {
			reviewer := forgery.CreateUser(t, nil)
			repo, prs := newPullStack(t, user2, map[*user_model.User]perm.AccessMode{reviewer: perm.AccessModeWrite})
			review := approvePull(t, repo, prs[1], reviewer)
			// a lands by a merge commit and b is retargeted to main: its merge base is still the head of a
			merged, err := mergeStack(t, user2, repo, prs[0], repo_model.MergeStyleMerge, stackHeads(t, repo, prs[0]))
			require.NoError(t, err)
			assert.Equal(t, indexes(prs[0]), merged)
			assert.Equal(t, "main", unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: prs[1].ID}).BaseBranch)
			assert.False(t, isStale(review))
		})

		t.Run("SharedCommitsMergedFirst", func(t *testing.T) {
			reviewer := forgery.CreateUser(t, nil)
			repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
				Files:         forgery.MapFS{"README.md": forgery.MapFile("stack")},
				Collaborators: map[*user_model.User]perm.AccessMode{reviewer: perm.AccessModeWrite},
			})
			// x is built on y, both target main
			stackCommit(t, user2, repo, "main", "y", "create", "y.txt", "y")
			stackCommit(t, user2, repo, "y", "x", "create", "x.txt", "x")
			y := stackPull(t, user2, repo, "main", "y")
			x := stackPull(t, user2, repo, "main", "x")
			waitChecked(t, y, x)
			review := approvePull(t, repo, x, reviewer)

			gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			oldID, err := gitRepo.GetBranchCommitID("main")
			require.NoError(t, err)
			merged, err := mergeStack(t, user2, repo, y, repo_model.MergeStyleMerge, stackHeads(t, repo, y))
			require.NoError(t, err)
			assert.Equal(t, indexes(y), merged)
			newID, err := gitRepo.GetBranchCommitID("main")
			require.NoError(t, err)
			// the merge base of x moved forward to the head of y: x only lost commits
			pull_service.TestPullRequest(t.Context(), user2, repo.ID, time.Now().UnixNano(), "main", true, oldID, newID)
			assert.False(t, isStale(review))
		})

		// main protected, dismissing stale approvals: PR a (main <- a) and PR b (a <- b), both approved
		protectMain := func(t *testing.T, repo *repo_model.Repository, ignoreStale bool) {
			require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, &git_model.ProtectedBranch{
				RepoID:                repo.ID,
				RuleName:              "main",
				RequiredApprovals:     1,
				DismissStaleApprovals: true,
				IgnoreStaleApprovals:  ignoreStale,
			}, git_model.WhitelistOptions{}))
		}

		t.Run("StaleApprovalDismissedOnBase", func(t *testing.T) {
			approver := forgery.CreateUser(t, nil)
			repo, prs := newPullStack(t, user2, map[*user_model.User]perm.AccessMode{approver: perm.AccessModeWrite})
			prs = prs[:2]
			protectMain(t, repo, false)
			waitChecked(t, prs...)
			approvePull(t, repo, prs[0], approver)
			review := approvePull(t, repo, prs[1], approver)
			// an unreviewed commit on b: a has no rule, so its approval is stale but not dismissed
			forcePushBranch(t, user2, repo, "b", "b-new", "evil.txt", "evil")
			r := unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: review.ID})
			require.True(t, r.Stale)
			require.False(t, r.Dismissed)
			waitChecked(t, prs...)

			merged, err := mergeStack(t, user2, repo, prs[1], repo_model.MergeStyleMerge, stackHeads(t, repo, prs...))
			assert.Empty(t, merged)
			requireStackMergeError(t, err, prs[1].Index)
			assertMerged(t, false, prs...)
			// the check wrote nothing
			assert.False(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: review.ID}).Dismissed)

			// a manual retarget dismisses it, like the stack merge would have
			b := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: prs[1].ID})
			require.NoError(t, b.LoadIssue(db.DefaultContext))
			b.Issue.Repo = repo
			require.NoError(t, pull_service.ChangeTargetBranch(db.DefaultContext, b, user2, "main"))
			assert.True(t, unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: review.ID}).Dismissed)
		})

		t.Run("ReviewKeepsMergeBase", func(t *testing.T) {
			reviewer := forgery.CreateUser(t, nil)
			repo, prs := newPullStack(t, user2, map[*user_model.User]perm.AccessMode{reviewer: perm.AccessModeWrite})
			waitChecked(t, prs...)
			b := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: prs[1].ID})
			require.NotEmpty(t, b.MergeBase)
			review := approvePull(t, repo, prs[1], reviewer)
			assert.Equal(t, b.MergeBase, unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: review.ID}).MergeBase)
		})

		// a head that is pushed away and back is the reviewed diff again, but only over the merge base of the review
		pushedAwayAndBack := func(t *testing.T, moveBase bool) bool {
			reviewer := forgery.CreateUser(t, nil)
			repo, prs := newPullStack(t, user2, map[*user_model.User]perm.AccessMode{reviewer: perm.AccessModeWrite})
			waitChecked(t, prs...)
			review := approvePull(t, repo, prs[1], reviewer)
			gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			origID, err := gitRepo.GetBranchCommitID("b")
			require.NoError(t, err)

			forcePushBranch(t, user2, repo, "b", "b-new", "evil.txt", "evil")
			require.True(t, isStale(review))
			if moveBase {
				forcePushBranch(t, user2, repo, "a", "a-new", "a2.txt", "other")
			}
			awayID, err := gitRepo.GetBranchCommitID("b")
			require.NoError(t, err)
			_, _, err = git.NewCommand(t.Context(), "update-ref").AddDynamicArguments("refs/heads/b", origID).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
			require.NoError(t, err)
			pull_service.TestPullRequest(t.Context(), user2, repo.ID, time.Now().UnixNano(), "b", true, awayID, origID)
			return isStale(review)
		}
		t.Run("PushedAwayAndBack", func(t *testing.T) {
			assert.False(t, pushedAwayAndBack(t, false))
		})
		t.Run("PushedAwayAndBackOverOtherBase", func(t *testing.T) {
			assert.True(t, pushedAwayAndBack(t, true))
		})

		// A writer hides a change in b with real pushes: the change goes on a and on b, so b's diff over a doesn't show
		// it, then a is pushed back. b's approval must not count for the change it never showed.
		hiddenChange := func(t *testing.T, ignoreStale bool) {
			approver := forgery.CreateUser(t, nil)
			writer := forgery.CreateUser(t, nil)
			repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
				Files: forgery.MapFS{"README.md": forgery.MapFile("stack")},
				Collaborators: map[*user_model.User]perm.AccessMode{
					approver: perm.AccessModeWrite,
					writer:   perm.AccessModeWrite,
				},
			})
			stackCommit(t, user2, repo, "main", "a", "create", "a.txt", "a")
			stackCommit(t, user2, repo, "a", "b", "create", "b.txt", "b")
			prs := []*issues_model.PullRequest{stackPull(t, user2, repo, "main", "a"), stackPull(t, user2, repo, "a", "b")}
			require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, &git_model.ProtectedBranch{
				RepoID:                repo.ID,
				RuleName:              "main",
				RequiredApprovals:     1,
				DismissStaleApprovals: !ignoreStale,
				IgnoreStaleApprovals:  ignoreStale,
			}, git_model.WhitelistOptions{}))
			waitChecked(t, prs...)
			approvePull(t, repo, prs[0], approver)
			review := approvePull(t, repo, prs[1], approver)

			cloneURL, _ := url.Parse(u.String() + repo.FullName() + ".git")
			cloneURL.User = url.UserPassword(writer.Name, userPassword)
			dstPath := t.TempDir()
			require.NoError(t, git.CloneWithArgs(t.Context(), nil, cloneURL.String(), dstPath, git.CloneRepoOptions{}))
			doGitSetRemoteURL(dstPath, "origin", cloneURL)(t)
			run := func(args ...string) string {
				t.Helper()
				stdout, _, err := git.NewCommand(t.Context()).AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{Dir: dstPath})
				require.NoError(t, err)
				return strings.TrimSpace(stdout)
			}
			addEvil := func(branch string) {
				t.Helper()
				run("checkout", "-q", branch)
				require.NoError(t, os.WriteFile(filepath.Join(dstPath, "evil.txt"), []byte("evil"), 0o600))
				run("add", "evil.txt")
				run("-c", "user.name=writer", "-c", "user.email=writer@example.com", "commit", "-q", "-m", "evil")
				run("push", "-q", "origin", branch)
			}
			h1 := run("rev-parse", "origin/a")

			// 1. a gets the change: its approval is stale
			addEvil("a")
			waitPullSynced(t, repo, prs...)
			// 2. b gets the same change, which its diff over a doesn't show
			addEvil("b")
			waitPullSynced(t, repo, prs...)
			assert.True(t, isStale(review))
			// 3. a is pushed back: b now adds the change, and its approval stays stale
			run("push", "-q", "--force", "origin", h1+":refs/heads/a")
			waitPullSynced(t, repo, prs...)
			assert.True(t, isStale(review))

			// 4. a is approved again at its old head; the stack stops at b and the change never reaches main
			approvePull(t, repo, prs[0], approver)
			merged, err := mergeStack(t, user2, repo, prs[1], repo_model.MergeStyleMerge, stackHeads(t, repo, prs...))
			assert.Empty(t, merged)
			innerErr := requireStackMergeError(t, err, prs[1].Index)
			assert.True(t, models.IsErrDisallowedToMerge(innerErr), "%v", innerErr)
			assertMerged(t, false, prs...)

			gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			mainCommit, err := gitRepo.GetBranchCommit("main")
			require.NoError(t, err)
			_, err = mainCommit.GetTreeEntryByPath("evil.txt")
			assert.True(t, git.IsErrNotExist(err), "%v", err)
		}
		t.Run("HiddenChangeDismiss", func(t *testing.T) {
			hiddenChange(t, false)
		})
		t.Run("HiddenChangeIgnoreStale", func(t *testing.T) {
			hiddenChange(t, true)
		})

		// A writer hides a change behind a merge base, then force-pushes a new head whose TREE equals the previous
		// head's while the change is now the pull request's own content, and relies on a race that leaves the pull
		// request's recorded merge base at the clean base. Deciding staleness by comparing the two heads (equal trees
		// over an equal merge base) wrongly keeps the approval; deciding it from the diff each review saw does not.
		treeEqualMergeTrick := func(t *testing.T, ignoreStale bool) {
			approver := forgery.CreateUser(t, nil)
			writer := forgery.CreateUser(t, nil)
			repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
				Files: forgery.MapFS{"README.md": forgery.MapFile("stack")},
				Collaborators: map[*user_model.User]perm.AccessMode{
					approver: perm.AccessModeWrite,
					writer:   perm.AccessModeWrite,
				},
			})
			stackCommit(t, user2, repo, "main", "a", "create", "a.txt", "a")
			stackCommit(t, user2, repo, "a", "b", "create", "b.txt", "b")
			prs := []*issues_model.PullRequest{stackPull(t, user2, repo, "main", "a"), stackPull(t, user2, repo, "a", "b")}
			require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, &git_model.ProtectedBranch{
				RepoID:                repo.ID,
				RuleName:              "main",
				RequiredApprovals:     1,
				DismissStaleApprovals: !ignoreStale,
				IgnoreStaleApprovals:  ignoreStale,
			}, git_model.WhitelistOptions{}))
			waitChecked(t, prs...)
			approvePull(t, repo, prs[0], approver)
			review := approvePull(t, repo, prs[1], approver)

			cloneURL, _ := url.Parse(u.String() + repo.FullName() + ".git")
			cloneURL.User = url.UserPassword(writer.Name, userPassword)
			dstPath := t.TempDir()
			require.NoError(t, git.CloneWithArgs(t.Context(), nil, cloneURL.String(), dstPath, git.CloneRepoOptions{}))
			doGitSetRemoteURL(dstPath, "origin", cloneURL)(t)
			run := func(args ...string) string {
				t.Helper()
				stdout, _, err := git.NewCommand(t.Context()).AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{Dir: dstPath})
				require.NoError(t, err)
				return strings.TrimSpace(stdout)
			}
			h1 := run("rev-parse", "origin/a") // a at its clean head, the merge base the review was made against
			h2 := run("rev-parse", "origin/b") // b at its reviewed head

			// 1. push U onto a, adding evil.txt
			run("checkout", "-q", "a")
			require.NoError(t, os.WriteFile(filepath.Join(dstPath, "evil.txt"), []byte("evil"), 0o600))
			run("add", "evil.txt")
			run("-c", "user.name=writer", "-c", "user.email=writer@example.com", "commit", "-q", "-m", "evil on a")
			run("push", "-q", "origin", "a")
			waitPullSynced(t, repo, prs...)

			// 2. merge a(U) into b -> Y, push Y: evil is in b's merge base, not its diff, so the approval stays fresh
			run("fetch", "-q", "origin")
			run("checkout", "-q", "b")
			run("-c", "user.name=writer", "-c", "user.email=writer@example.com", "merge", "--no-edit", "origin/a")
			yCommit := run("rev-parse", "HEAD")
			yTree := run("rev-parse", "HEAD^{tree}")
			run("push", "-q", "origin", "b")
			waitPullSynced(t, repo, prs...)
			require.False(t, isStale(review), "the merge keeps evil out of the pull request's diff")

			// 3. build Z = H2 + a commit that adds evil.txt, so Z's tree equals Y's, and land its objects in the base
			//    repository under a throwaway ref (no pull request points at it, so nothing re-checks b here)
			run("checkout", "-q", h2)
			require.NoError(t, os.WriteFile(filepath.Join(dstPath, "evil.txt"), []byte("evil"), 0o600))
			run("add", "evil.txt")
			run("-c", "user.name=writer", "-c", "user.email=writer@example.com", "commit", "-q", "-m", "evil on b")
			z := run("rev-parse", "HEAD")
			require.Equal(t, yTree, run("rev-parse", "HEAD^{tree}"), "Z must have the same tree as Y for the trick")
			run("push", "-q", "origin", z+":refs/heads/ztmp")
			waitPullSynced(t, repo, prs...)

			// The race the attacker wins: b's recorded merge base is back at the clean base (a was reset to H1 before
			// b's merge base was recomputed) while its approval is still fresh, and a is reset to its clean head.
			prB := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: prs[1].ID})
			prB.MergeBase = h1
			require.NoError(t, prB.UpdateColsIfNotMerged(db.DefaultContext, "merge_base"))
			for _, ref := range []string{"refs/heads/a", prs[0].GetGitRefName()} {
				_, _, resetErr := git.NewCommand(t.Context(), "update-ref").AddDynamicArguments(ref, h1).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
				require.NoError(t, resetErr)
			}
			require.False(t, isStale(review))

			// 4. move b's head from Y to Z through the real sync path: the diff now adds evil.txt as b's own content.
			//    TestPullRequest runs the validation synchronously, so the staleness is decided when it returns.
			_, _, moveErr := git.NewCommand(t.Context(), "update-ref").AddDynamicArguments("refs/heads/b", z).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
			require.NoError(t, moveErr)
			pull_service.TestPullRequest(t.Context(), writer, repo.ID, time.Now().UnixNano(), "b", true, yCommit, z)
			assert.True(t, isStale(review), "Z carries evil as the pull request's own content")

			// the stack stops at b and evil.txt never reaches main
			approvePull(t, repo, prs[0], approver)
			merged, err := mergeStack(t, user2, repo, prs[1], repo_model.MergeStyleMerge, stackHeads(t, repo, prs...))
			assert.Empty(t, merged)
			innerErr := requireStackMergeError(t, err, prs[1].Index)
			assert.True(t, models.IsErrDisallowedToMerge(innerErr), "%v", innerErr)
			assertMerged(t, false, prs...)

			gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			mainCommit, err := gitRepo.GetBranchCommit("main")
			require.NoError(t, err)
			_, err = mainCommit.GetTreeEntryByPath("evil.txt")
			assert.True(t, git.IsErrNotExist(err), "%v", err)
		}
		t.Run("TreeEqualMergeTrickDismiss", func(t *testing.T) {
			treeEqualMergeTrick(t, false)
		})
		t.Run("TreeEqualMergeTrickIgnoreStale", func(t *testing.T) {
			treeEqualMergeTrick(t, true)
		})

		// only an approval's stale flag gates a merge, so a head push recomputes approvals and leaves comment reviews
		// (which a reader can create at will) untouched
		t.Run("CommentReviewsNotRecomputed", func(t *testing.T) {
			approver := forgery.CreateUser(t, nil)
			reader := forgery.CreateUser(t, nil)
			repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
				Files: forgery.MapFS{"README.md": forgery.MapFile("stack")},
				Collaborators: map[*user_model.User]perm.AccessMode{
					approver: perm.AccessModeWrite,
					reader:   perm.AccessModeRead,
				},
			})
			stackCommit(t, user2, repo, "main", "a", "create", "a.txt", "a")
			pr := stackPull(t, user2, repo, "main", "a")
			require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, &git_model.ProtectedBranch{
				RepoID:               repo.ID,
				RuleName:             "main",
				RequiredApprovals:    1,
				IgnoreStaleApprovals: true,
			}, git_model.WhitelistOptions{}))
			rule, err := git_model.GetFirstMatchProtectedBranchRule(db.DefaultContext, repo.ID, "main")
			require.NoError(t, err)
			waitChecked(t, pr)

			approval := approvePull(t, repo, pr, approver)
			comments := []*issues_model.Review{
				commentPull(t, repo, pr, reader, "a comment review"),
				commentPull(t, repo, pr, reader, "another comment review"),
				commentPull(t, repo, pr, reader, "a third comment review"),
			}
			require.False(t, isStale(approval))
			loaded := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
			assert.EqualValues(t, 1, issues_model.GetGrantedApprovalsCount(db.DefaultContext, rule, loaded))

			// a head push that changes the diff stales the approval and gates the merge
			forcePushBranch(t, user2, repo, "a", "a-new", "evil.txt", "evil")
			waitPullSynced(t, repo, pr)
			assert.True(t, isStale(approval))
			loaded = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
			assert.EqualValues(t, 0, issues_model.GetGrantedApprovalsCount(db.DefaultContext, rule, loaded))

			// the comment reviews, which no merge gate reads, are left as they were: the push did no git work for them
			for _, c := range comments {
				assert.False(t, isStale(c), "comment review %d must not be recomputed", c.ID)
			}
		})

		// updating the head from the base branch replays the reviewed changes: the approval stays fresh
		for _, rebase := range []bool{false, true} {
			t.Run(fmt.Sprintf("UpdateBranchKeepsApproval-rebase=%v", rebase), func(t *testing.T) {
				reviewer := forgery.CreateUser(t, nil)
				lines := strings.Repeat("line\n", 20)
				repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
					Files:         forgery.MapFS{"README.md": forgery.MapFile("stack"), "f.txt": forgery.MapFile("first\n" + lines + "last\n")},
					Collaborators: map[*user_model.User]perm.AccessMode{reviewer: perm.AccessModeWrite},
				})
				stackCommit(t, user2, repo, "main", "x", "update", "f.txt", "first\n"+lines+"changed by x\n")
				x := stackPull(t, user2, repo, "main", "x")
				waitChecked(t, x)
				review := approvePull(t, repo, x, reviewer)
				// main changes the same file elsewhere
				stackCommit(t, user2, repo, "main", "main", "update", "f.txt", "changed by main\n"+lines+"last\n")
				waitPullSynced(t, repo, x)
				require.False(t, isStale(review))

				x = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: x.ID})
				require.NoError(t, pull_service.Update(db.DefaultContext, x, user2, "update", rebase))
				waitPullSynced(t, repo, x)
				assert.False(t, isStale(review))
			})
		}

		for _, style := range []repo_model.MergeStyle{repo_model.MergeStyleSquash, repo_model.MergeStyleRebase} {
			for _, ignoreStale := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s-ignoreStale=%v", style, ignoreStale), func(t *testing.T) {
					approver := forgery.CreateUser(t, nil)
					repo, prs := newPullStack(t, user2, map[*user_model.User]perm.AccessMode{approver: perm.AccessModeWrite})
					// main moves on, so a rebase changes the commits of a
					stackCommit(t, user2, repo, "main", "main", "create", "other.txt", "other")
					protectMain(t, repo, ignoreStale)
					waitChecked(t, prs...)
					for _, pr := range prs {
						approvePull(t, repo, pr, approver)
					}
					merged, err := mergeStack(t, user2, repo, prs[2], style, stackHeads(t, repo, prs...))
					require.NoError(t, err)
					assert.Equal(t, indexes(prs...), merged)
					assertMerged(t, true, prs...)
				})
			}
		}
	})
}
