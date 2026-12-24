// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	pull_service "forgejo.org/services/pull"
	"forgejo.org/tests/forgery"

	"github.com/PuerkitoBio/goquery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const restackLines = "1\n2\n3\n4\n5\n6\n7\n8\n"

// newSquashStack creates main <- a <- b: a changes lines 8 and 7 of f.txt in two commits, b changes line 7 again, so b
// conflicts with main once a is squash-merged. ownLine1 is what b also writes on line 1, "" for nothing.
func newSquashStack(t *testing.T, user *user_model.User, collaborators map[*user_model.User]perm.AccessMode, ownLine1 string) (*repo_model.Repository, *issues_model.PullRequest, *issues_model.PullRequest) {
	t.Helper()
	repo := forgery.CreateRepository(t, user, &forgery.CreateRepositoryOptions{
		Files:         forgery.MapFS{"f.txt": forgery.MapFile(restackLines)},
		Collaborators: collaborators,
	})
	stackCommit(t, user, repo, "main", "a", "update", "f.txt", strings.Replace(restackLines, "8", "8a", 1))
	stackCommit(t, user, repo, "a", "a", "update", "f.txt", strings.NewReplacer("8", "8a", "7", "7a").Replace(restackLines))
	a := stackPull(t, user, repo, "main", "a")
	own := strings.NewReplacer("8", "8a", "7", "7b").Replace(restackLines)
	if ownLine1 != "" {
		own = strings.Replace(own, "1", ownLine1, 1)
	}
	stackCommit(t, user, repo, "a", "b", "update", "f.txt", own)
	b := stackPull(t, user, repo, "a", "b")
	waitChecked(t, a, b)
	return repo, a, b
}

func restackBranchCommit(t *testing.T, repo *repo_model.Repository, branch string) *git.Commit {
	t.Helper()
	gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
	require.NoError(t, err)
	defer gitRepo.Close()
	commit, err := gitRepo.GetBranchCommit(branch)
	require.NoError(t, err)
	return commit
}

func fileAt(t *testing.T, repo *repo_model.Repository, branch string) string {
	t.Helper()
	content, err := restackBranchCommit(t, repo, branch).GetFileContent("f.txt", 0)
	require.NoError(t, err)
	return content
}

func protectRestackBranch(t *testing.T, repo *repo_model.Repository, rule *git_model.ProtectedBranch, opts git_model.WhitelistOptions) {
	t.Helper()
	rule.RepoID = repo.ID
	require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, rule, opts))
}

func TestPullRestack(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

		t.Run("SquashRestackMerge", func(t *testing.T) {
			repo, a, b := newSquashStack(t, user2, nil, "")
			oldA := restackBranchCommit(t, repo, "a").ID.String()

			merged, err := mergeStack(t, user2, repo, b, repo_model.MergeStyleSquash, stackHeads(t, repo, a, b))
			assert.Equal(t, indexes(a), merged)
			require.ErrorIs(t, requireStackMergeError(t, err, b.Index), pull_service.ErrStackRestacked)
			assertMerged(t, true, a)
			assertMerged(t, false, b)

			// only the own commit of b is left, on top of the squashed a
			head := restackBranchCommit(t, repo, "b")
			require.Equal(t, 1, head.ParentCount())
			parent, err := head.ParentID(0)
			require.NoError(t, err)
			assert.Equal(t, restackBranchCommit(t, repo, "main").ID, parent)
			assert.Equal(t, strings.NewReplacer("8", "8a", "7", "7b").Replace(restackLines), fileAt(t, repo, "b"))
			assert.Equal(t, oldA, restackBranchCommit(t, repo, "a").ID.String(), "the branch of the merged pull request is left alone")

			// once its checks ran on the new head, it merges
			waitPullSynced(t, repo, b)
			waitChecked(t, b)
			b = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: b.ID})
			assert.Equal(t, issues_model.PullRequestStatusMergeable, b.Status)
			merged, err = mergeStack(t, user2, repo, b, repo_model.MergeStyleSquash, stackHeads(t, repo, b))
			require.NoError(t, err)
			assert.Equal(t, indexes(b), merged)
			assert.Equal(t, strings.NewReplacer("8", "8a", "7", "7b").Replace(restackLines), fileAt(t, repo, "main"))
		})

		// c is still on the old b after Merge stack restacked b: restacking c replays only its own commit
		t.Run("ChildAfterParentRestack", func(t *testing.T) {
			repo, a, b := newSquashStack(t, user2, nil, "")
			stackCommit(t, user2, repo, "b", "c", "create", "c.txt", "c")
			c := stackPull(t, user2, repo, "b", "c")
			waitChecked(t, c)
			oldB := restackBranchCommit(t, repo, "b").ID.String()

			_, err := mergeStack(t, user2, repo, c, repo_model.MergeStyleSquash, stackHeads(t, repo, a, b, c))
			require.ErrorIs(t, requireStackMergeError(t, err, b.Index), pull_service.ErrStackRestacked)
			waitPullSynced(t, repo, b, c)
			// the force push of b is in its timeline
			require.Eventually(t, func() bool {
				return unittest.GetCount(t, &issues_model.Comment{IssueID: b.IssueID, Type: issues_model.CommentTypePullRequestPush}) > 0
			}, 10*time.Second, 50*time.Millisecond)
			waitChecked(t, b, c)

			b = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: b.ID})
			c = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: c.ID})
			restacked, err := pull_service.RestackStack(db.DefaultContext, user2, c, stackHeads(t, repo, b, c))
			require.NoError(t, err)
			assert.Equal(t, indexes(c), restacked)
			newC := restackBranchCommit(t, repo, "c")
			require.Equal(t, 1, newC.ParentCount())
			parent, err := newC.ParentID(0)
			require.NoError(t, err)
			assert.Equal(t, restackBranchCommit(t, repo, "b").ID, parent)
			assert.NotEqual(t, oldB, parent.String())

			// nothing left to do
			waitPullSynced(t, repo, c)
			restacked, err = pull_service.RestackStack(db.DefaultContext, user2, c, stackHeads(t, repo, b, c))
			require.NoError(t, err)
			assert.Empty(t, restacked)
		})

		// without the right to force-push to b, Merge stack stops at the conflict as before
		t.Run("ProtectedHead", func(t *testing.T) {
			repo, a, b := newSquashStack(t, user2, nil, "")
			protectRestackBranch(t, repo, &git_model.ProtectedBranch{RuleName: "b", CanPush: true}, git_model.WhitelistOptions{})
			oldB := restackBranchCommit(t, repo, "b").ID.String()

			merged, err := mergeStack(t, user2, repo, b, repo_model.MergeStyleSquash, stackHeads(t, repo, a, b))
			assert.Equal(t, indexes(a), merged)
			require.ErrorIs(t, requireStackMergeError(t, err, b.Index), pull_service.ErrNotMergeableState)
			assert.Equal(t, oldB, restackBranchCommit(t, repo, "b").ID.String())
			b = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: b.ID})
			assert.Equal(t, issues_model.PullRequestStatusConflict, b.Status)

			_, err = pull_service.Restack(db.DefaultContext, user2, b, oldB, "")
			require.ErrorIs(t, err, pull_service.ErrRestackRefused)
		})

		// the force-push allow-list lets the restack through, the rest of the rule is checked by the hook
		t.Run("HookRefuses", func(t *testing.T) {
			repo, a, b := newSquashStack(t, user2, nil, "")
			protectRestackBranch(t, repo, &git_model.ProtectedBranch{RuleName: "b", CanPush: true, RequireSignedCommits: true},
				git_model.WhitelistOptions{ForcePushUserIDs: []int64{user2.ID}})
			b = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: b.ID})
			ok, err := pull_service.CanRestack(db.DefaultContext, user2, b)
			require.NoError(t, err)
			require.True(t, ok)
			oldB := restackBranchCommit(t, repo, "b").ID.String()
			aHead := restackBranchCommit(t, repo, "a").ID.String()

			merged, err := mergeStack(t, user2, repo, b, repo_model.MergeStyleSquash, stackHeads(t, repo, a, b))
			assert.Equal(t, indexes(a), merged)
			require.ErrorIs(t, requireStackMergeError(t, err, b.Index), pull_service.ErrNotMergeableState)
			assert.Equal(t, oldB, restackBranchCommit(t, repo, "b").ID.String())

			// the hook refused the unsigned rebased commit
			b = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: b.ID})
			require.Equal(t, "main", b.BaseBranch)
			_, err = pull_service.Restack(db.DefaultContext, user2, b, oldB, aHead)
			require.True(t, git.IsErrPushRejected(err), "%v", err)
			assert.Equal(t, oldB, restackBranchCommit(t, repo, "b").ID.String())
		})

		// b's own commit conflicts with main too: the branch is left as it was
		t.Run("Conflict", func(t *testing.T) {
			repo, a, b := newSquashStack(t, user2, nil, "1b")
			stackCommit(t, user2, repo, "main", "main", "update", "f.txt", strings.Replace(restackLines, "1", "1main", 1))
			waitChecked(t, a, b)
			oldB := restackBranchCommit(t, repo, "b").ID.String()

			merged, err := mergeStack(t, user2, repo, b, repo_model.MergeStyleSquash, stackHeads(t, repo, a, b))
			assert.Equal(t, indexes(a), merged)
			var conflict pull_service.ErrRestackConflict
			require.ErrorAs(t, requireStackMergeError(t, err, b.Index), &conflict)
			assert.Equal(t, oldB, conflict.CommitSHA)
			assert.Equal(t, oldB, restackBranchCommit(t, repo, "b").ID.String())
			assertMerged(t, false, b)
		})

		// p was fast-forwarded to c's own commit and then force-pushed elsewhere: the old head of p that the force
		// push replaced is c's commit, which restacking onto it would drop, so c is rebased with every commit p lacks
		t.Run("ParentFastForwardedToChild", func(t *testing.T) {
			repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
				Files: forgery.MapFS{"README.md": forgery.MapFile("stack")},
			})
			stackCommit(t, user2, repo, "main", "p", "create", "p.txt", "p")
			p := stackPull(t, user2, repo, "main", "p")
			stackCommit(t, user2, repo, "p", "c", "create", "c.txt", "c")
			c := stackPull(t, user2, repo, "p", "c")
			waitChecked(t, p, c)
			c1 := restackBranchCommit(t, repo, "c").ID.String()

			dir := t.TempDir()
			cloneURL, _ := url.Parse(u.String())
			cloneURL.Path = repo.FullName() + ".git"
			cloneURL.User = url.UserPassword(user2.Name, userPassword)
			require.NoError(t, git.Clone(t.Context(), cloneURL.String(), dir, git.CloneRepoOptions{}))
			doGitSetRemoteURL(dir, "origin", cloneURL)(t)
			doGitPushTestRepository(dir, "origin", c1+":refs/heads/p")(t)
			waitPullSynced(t, repo, p)

			// p is force-pushed to a new commit on main
			for _, args := range [][]string{
				{"checkout", "origin/main"},
				{"-c", "user.name=user2", "-c", "user.email=user2@example.com", "commit", "--allow-empty", "-m", "p2"},
			} {
				_, _, err := git.NewCommand(t.Context()).AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{Dir: dir})
				require.NoError(t, err)
			}
			doGitPushTestRepository(dir, "--force", "origin", "HEAD:refs/heads/p")(t)
			require.Eventually(t, func() bool {
				return unittest.GetCount(t, &issues_model.Comment{IssueID: p.IssueID, Type: issues_model.CommentTypePullRequestPush}) > 1
			}, 10*time.Second, 50*time.Millisecond)
			waitPullSynced(t, repo, p, c)
			waitChecked(t, p, c)

			p = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: p.ID})
			c = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: c.ID})
			restacked, err := pull_service.RestackStack(db.DefaultContext, user2, c, stackHeads(t, repo, p, c))
			require.NoError(t, err)
			assert.Equal(t, indexes(c), restacked)
			head := restackBranchCommit(t, repo, "c")
			for _, file := range []string{"c.txt", "p.txt"} {
				content, err := head.GetFileContent(file, 0)
				require.NoError(t, err, file)
				assert.Equal(t, strings.TrimSuffix(file, ".txt"), content)
			}
			isAncestor, err := head.HasPreviousCommit(restackBranchCommit(t, repo, "p").ID)
			require.NoError(t, err)
			assert.True(t, isAncestor, "c is on the new head of p")
		})
	})
}

// restackFormHeads returns the "head" fields of the Restack form of the page.
func restackFormHeads(doc *HTMLDoc) []string {
	var heads []string
	doc.Find(`#pull-stack-restack input[name="head"]`).Each(func(_ int, s *goquery.Selection) {
		heads = append(heads, s.AttrOr("value", ""))
	})
	return heads
}

func TestPullRestackWeb(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		user4 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
		owner := loginUser(t, "user2")
		reader := loginUser(t, "user4")

		postRestack := func(t *testing.T, pr *issues_model.PullRequest, repo *repo_model.Repository, heads []string) string {
			t.Helper()
			link := fmt.Sprintf("%s/pulls/%d", repo.Link(), pr.Index)
			resp := owner.MakeRequest(t, NewRequestWithURLValues(t, "POST", link+"/restack", url.Values{"head": heads}), http.StatusSeeOther)
			assert.Equal(t, link, resp.Header().Get("Location"))
			resp = owner.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK)
			return strings.Join(strings.Fields(NewHTMLParser(t, resp.Body).Find(".flash-message").Text()), " ")
		}

		t.Run("NotNeeded", func(t *testing.T) {
			repo, prs := newPullStack(t, user2, nil)
			waitChecked(t, prs...)
			assert.Zero(t, stackPage(t, owner, repo, prs[2]).Find("#pull-stack-restack").Length())
		})

		t.Run("ReadOnlyMove", func(t *testing.T) {
			repo, a, b := newSquashStack(t, user2, nil, "")
			stackCommit(t, user2, repo, "b", "c", "create", "c.txt", "c")
			c := stackPull(t, user2, repo, "b", "c")
			waitChecked(t, c)
			a = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: a.ID})
			gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
			require.NoError(t, err)
			require.NoError(t, pull_service.Merge(db.DefaultContext, a, user2, gitRepo, repo_model.MergeStyleSquash, "", "squash a", false))
			gitRepo.Close()
			require.NoError(t, pull_service.RetargetChildrenOnMerge(db.DefaultContext, user2, a))
			waitChecked(t, b, c)
			heads := restackFormHeads(stackPage(t, owner, repo, c))
			require.Len(t, heads, 2)
			oldB := restackBranchCommit(t, repo, "b").ID

			readOnlyMove(t, repo)
			assert.Zero(t, stackPage(t, owner, repo, c).Find("#pull-stack-restack").Length(), "no restack while the repository is read-only")
			assert.Contains(t, postRestack(t, c, repo, heads), "read-only while it moves to another storage location")
			b = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: b.ID})
			_, err = pull_service.Restack(db.DefaultContext, user2, b, oldB.String(), "")
			assert.True(t, repo_model.IsErrSwitchingStorage(err), err)
			assert.Equal(t, oldB, restackBranchCommit(t, repo, "b").ID, "the branch is left alone")
		})

		t.Run("AfterSquash", func(t *testing.T) {
			repo, a, b := newSquashStack(t, user2, map[*user_model.User]perm.AccessMode{user4: perm.AccessModeRead}, "")
			stackCommit(t, user2, repo, "b", "c", "create", "c.txt", "c")
			c := stackPull(t, user2, repo, "b", "c")
			waitChecked(t, c)

			// a is squash-merged on its own: b moves onto main and conflicts, c is still stacked on b
			a = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: a.ID})
			gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
			require.NoError(t, err)
			require.NoError(t, pull_service.Merge(db.DefaultContext, a, user2, gitRepo, repo_model.MergeStyleSquash, "", "squash a", false))
			gitRepo.Close()
			require.NoError(t, pull_service.RetargetChildrenOnMerge(db.DefaultContext, user2, a))
			waitChecked(t, b, c)
			b = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: b.ID})
			require.Equal(t, "main", b.BaseBranch)
			require.Equal(t, issues_model.PullRequestStatusConflict, b.Status)

			assert.Zero(t, stackPage(t, reader, repo, c).Find("#pull-stack-restack").Length(), "a reader can't restack")
			doc := stackPage(t, owner, repo, c)
			assert.Contains(t, doc.Find("#pull-stack-restack").Text(), "Restack")
			heads := restackFormHeads(doc)
			require.Len(t, heads, 2)
			oldB := restackBranchCommit(t, repo, "b").ID

			// a stale page is refused and changes nothing
			stale := []string{heads[0], fmt.Sprintf("%d:%s", c.Index, oldB)}
			assert.Equal(t, "Nothing was restacked: the stack changed since you opened this page (#"+fmt.Sprint(c.Index)+" got new commits). Review it and try again.", postRestack(t, c, repo, stale))
			assert.Equal(t, oldB, restackBranchCommit(t, repo, "b").ID)

			assert.Equal(t, fmt.Sprintf("Restacked #%d and #%d.", b.Index, c.Index), postRestack(t, c, repo, heads))
			newB := restackBranchCommit(t, repo, "b")
			parent, err := newB.ParentID(0)
			require.NoError(t, err)
			assert.Equal(t, restackBranchCommit(t, repo, "main").ID, parent)
			newC := restackBranchCommit(t, repo, "c")
			require.Equal(t, 1, newC.ParentCount())
			parent, err = newC.ParentID(0)
			require.NoError(t, err)
			assert.Equal(t, newB.ID, parent, "c keeps only its own commit, on the new b")
			content, err := newC.GetFileContent("c.txt", 0)
			require.NoError(t, err)
			assert.Equal(t, "c", content)

			waitPullSynced(t, repo, b, c)
			waitChecked(t, b, c)
			assert.Equal(t, issues_model.PullRequestStatusMergeable, unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: b.ID}).Status)
			assert.Zero(t, stackPage(t, owner, repo, c).Find("#pull-stack-restack").Length(), "nothing left to restack")
		})
	})
}
