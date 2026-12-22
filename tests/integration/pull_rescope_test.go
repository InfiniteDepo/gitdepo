// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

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
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/json"
	api "forgejo.org/modules/structs"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rescopeEnv pushes to user2/repo1 from a clone, for pushes the contents API can't make (force pushes, empty commits).
type rescopeEnv struct {
	*approvalRulesEnv
	dir string
}

func (e *rescopeEnv) git(args ...string) string {
	e.t.Helper()
	stdout, stderr, err := git.NewCommand(git.DefaultContext, "-c", "user.name=Rescope", "-c", "user.email=rescope@example.com").
		AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{Dir: e.dir})
	require.NoError(e.t, err, stderr)
	return strings.TrimSpace(stdout)
}

// push moves branch to commit (force when needed) and waits until the pull requests are updated.
func (e *rescopeEnv) push(commit, branch string, force bool) {
	e.t.Helper()
	e.git("fetch", "origin")
	args := []string{"push", "origin", commit + ":refs/heads/" + branch}
	if force {
		args = append(args, "--force")
	}
	e.git(args...)
	e.settle()
}

// emptyCommit pushes a commit that changes no file onto branch.
func (e *rescopeEnv) emptyCommit(branch string) {
	e.t.Helper()
	e.git("fetch", "origin")
	e.git("checkout", "-B", "work", "origin/"+branch)
	e.git("commit", "--allow-empty", "-m", "nothing")
	e.push("HEAD", branch, false)
}

// settle waits until the pull request checks a push started have finished.
func (e *rescopeEnv) settle() {
	e.t.Helper()
	require.Eventually(e.t, func() bool { return !pullTaskRunning() }, 15*time.Second, 50*time.Millisecond)
}

func (e *rescopeEnv) issue(index int64) *issues_model.Issue {
	return unittest.AssertExistsAndLoadBean(e.t, &issues_model.Issue{RepoID: 1, Index: index})
}

func (e *rescopeEnv) comments(index int64, typ issues_model.CommentType) []*issues_model.Comment {
	var comments []*issues_model.Comment
	require.NoError(e.t, db.GetEngine(db.DefaultContext).Where("issue_id = ? AND type = ?", e.issue(index).ID, typ).OrderBy("id").Find(&comments))
	return comments
}

func (e *rescopeEnv) branchCommit(branch string) string {
	e.t.Helper()
	e.git("fetch", "origin")
	return e.git("rev-parse", "origin/"+branch)
}

// dismissed returns, per approving reviewer, whether their approval is dismissed.
func (e *rescopeEnv) dismissed(index int64) map[string]bool {
	reviews, err := issues_model.FindReviews(db.DefaultContext, issues_model.FindReviewOptions{
		ListOptions: db.ListOptionsAll, IssueID: e.issue(index).ID, Types: []issues_model.ReviewType{issues_model.ReviewTypeApprove},
	})
	require.NoError(e.t, err)
	require.NoError(e.t, reviews.LoadReviewers(db.DefaultContext))
	m := map[string]bool{}
	for _, r := range reviews {
		m[r.Reviewer.Name] = r.Dismissed
	}
	return m
}

func TestPullRescoping(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		e := &rescopeEnv{approvalRulesEnv: newApprovalRulesEnv(t), dir: t.TempDir()}
		cloneURL := *u
		cloneURL.Path = "/user2/repo1.git"
		cloneURL.User = url.UserPassword("user2", userPassword)
		doGitClone(e.dir, &cloneURL)(t)

		t.Run("Force push lists the added and removed commits", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e.base("rs-force")
			index := e.pr("rs-force", create("a.txt", "a"))
			a := e.branchCommit("head-rs-force")
			b := e.changeFiles("head-rs-force", "", create("b.txt", "b")).Commit.SHA
			c := e.changeFiles("rs-force", "rs-force-alt", create("c.txt", "c")).Commit.SHA
			e.settle()

			e.push(c, "head-rs-force", true)

			pushes := e.comments(index, issues_model.CommentTypePullRequestPush)
			require.NotEmpty(t, pushes)
			var data issues_model.PushActionContent
			require.NoError(t, json.Unmarshal([]byte(pushes[len(pushes)-1].Content), &data))
			assert.True(t, data.IsForcePush)
			assert.Equal(t, []string{b, c}, data.CommitIDs)
			assert.Equal(t, []string{c}, data.AddedCommitIDs)
			assert.Equal(t, []string{a, b}, data.RemovedCommitIDs)
			assert.False(t, data.More)

			resp := e.owner.Session.MakeRequest(t, NewRequestf(t, "GET", "/user2/repo1/pulls/%d", index), http.StatusOK)
			doc := NewHTMLParser(t, resp.Body)
			assert.Contains(t, doc.Find(".rescoped-added").Text(), "Added 1 commit")
			assert.Contains(t, doc.Find(".rescoped-removed").Text(), "Removed 2 commits")
			for _, id := range []string{a, b, c} {
				assert.Positive(t, doc.Find(fmt.Sprintf(".commits-list [href*='%s']", id)).Length(), id)
			}
		})

		t.Run("A target move that changes the diff is recorded", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e.base("rs-target")
			index := e.pr("rs-target", create("d.txt", "d"))
			d := e.branchCommit("head-rs-target")
			e.changeFiles("head-rs-target", "", create("e.txt", "e"))
			e.settle()

			// the target takes d: it leaves the pull request
			e.push(d, "rs-target", false)
			rescoped := e.comments(index, issues_model.CommentTypePullRequestRescoped)
			require.Len(t, rescoped, 1)
			assert.Equal(t, "rs-target", rescoped[0].NewRef)
			var data issues_model.PushActionContent
			require.NoError(t, json.Unmarshal([]byte(rescoped[0].Content), &data))
			assert.Empty(t, data.AddedCommitIDs)
			assert.Equal(t, []string{d}, data.RemovedCommitIDs)

			resp := e.owner.Session.MakeRequest(t, NewRequestf(t, "GET", "/user2/repo1/pulls/%d", index), http.StatusOK)
			doc := NewHTMLParser(t, resp.Body)
			assert.Contains(t, doc.Find(fmt.Sprintf("#issuecomment-%d", rescoped[0].ID)).Text(), "updated the target branch rs-target")
			assert.Contains(t, doc.Find(".rescoped-removed").Text(), "Removed 1 commit")

			// a commit on the target that leaves the merge base alone changes nothing
			e.changeFiles("rs-target", "", create("x.txt", "x"))
			e.settle()
			assert.Len(t, e.comments(index, issues_model.CommentTypePullRequestRescoped), 1)

			// a force push of the target that drops d gives it back to the pull request
			e.push(d+"~1", "rs-target", true)
			rescoped = e.comments(index, issues_model.CommentTypePullRequestRescoped)
			require.Len(t, rescoped, 2)
			data = issues_model.PushActionContent{}
			require.NoError(t, json.Unmarshal([]byte(rescoped[1].Content), &data))
			assert.Equal(t, []string{d}, data.AddedCommitIDs)
			assert.Empty(t, data.RemovedCommitIDs)
		})

		// each reset variant on the same sequence: approvals of user4 (owns docs/) and user5 (owns nothing), then a
		// push that leaves the diff alone, one that changes src/ and one that changes docs/
		for _, c := range []struct {
			mode                 string
			afterEmpty, afterSrc map[string]bool
			afterDocs            map[string]bool
		}{
			{
				git_model.DismissApprovalsDiffChanged,
				map[string]bool{"user4": false, "user5": false},
				map[string]bool{"user4": true, "user5": true},
				map[string]bool{"user4": true, "user5": true},
			},
			{
				git_model.DismissApprovalsAlways,
				map[string]bool{"user4": true, "user5": true},
				map[string]bool{"user4": true, "user5": true},
				map[string]bool{"user4": true, "user5": true},
			},
			{
				git_model.DismissApprovalsCodeOwners,
				map[string]bool{"user4": false, "user5": false},
				map[string]bool{"user4": false, "user5": false},
				map[string]bool{"user4": true, "user5": false},
			},
		} {
			t.Run("Reset approvals "+c.mode, func(t *testing.T) {
				defer tests.PrintCurrentTest(t)()
				base := "rs-reset-" + strings.ReplaceAll(c.mode, "_", "-")
				if c.mode == "" {
					base += "diff"
				}
				e.base(base, create("CODEOWNERS", "docs/.* @user4\n"))
				mode := c.mode
				req := NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/repo1/branch_protections", &api.CreateBranchProtectionOption{
					RuleName: base, RequiredApprovals: 1, DismissStaleApprovals: true, DismissStaleApprovalsMode: mode,
				}).AddTokenAuth(e.owner.Token)
				var bp api.BranchProtection
				DecodeJSON(t, e.owner.Session.MakeRequest(t, req, http.StatusCreated), &bp)
				assert.Equal(t, mode, bp.DismissStaleApprovalsMode)

				index := e.pr(base, create("docs/a.md", "a"), create("src/b.go", "b"))
				e.settle()
				e.approve("user4", index)
				e.approve("user5", index)

				e.emptyCommit("head-" + base)
				assert.Equal(t, c.afterEmpty, e.dismissed(index), "after a push that leaves the diff alone")

				e.setFile("head-"+base, "src/b.go", "b2")
				e.settle()
				assert.Equal(t, c.afterSrc, e.dismissed(index), "after a change of src/")

				e.setFile("head-"+base, "docs/a.md", "a2")
				e.settle()
				assert.Equal(t, c.afterDocs, e.dismissed(index), "after a change of docs/")
			})
		}

		// code owners mode: approvers of approval rules covering a changed file count as its owners, and a CODEOWNERS
		// file that can't be trusted dismisses every stale approval
		codeOwners := func(t *testing.T, base, codeowners string, rules []*api.ApprovalRule, change string, want map[string]bool) {
			t.Helper()
			e.base(base, create("CODEOWNERS", codeowners))
			req := NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/repo1/branch_protections", &api.CreateBranchProtectionOption{
				RuleName: base, DismissStaleApprovals: true, DismissStaleApprovalsMode: git_model.DismissApprovalsCodeOwners, ApprovalRules: rules,
			}).AddTokenAuth(e.owner.Token)
			e.owner.Session.MakeRequest(t, req, http.StatusCreated)
			index := e.pr(base, create("docs/a.md", "a"), create("src/b.go", "b"))
			e.settle()
			e.approve("user4", index)
			e.approve("user5", index)
			e.setFile("head-"+base, change, "changed")
			e.settle()
			assert.Equal(t, want, e.dismissed(index))
		}

		t.Run("Code owners mode counts approval rule approvers as owners", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			codeOwners(t, "rs-co-rule", "docs/.* @user4\n",
				[]*api.ApprovalRule{{Name: "src", RequiredCount: 1, Usernames: []string{"user5"}, PathPatterns: "src/**"}},
				"src/b.go", map[string]bool{"user4": false, "user5": true})
		})

		t.Run("Code owners mode with a rule for every path", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			codeOwners(t, "rs-co-all", "docs/.* @user4\n",
				[]*api.ApprovalRule{{Name: "all", RequiredCount: 1, Usernames: []string{"user5"}}},
				"src/b.go", map[string]bool{"user4": false, "user5": true})
		})

		t.Run("Code owners mode with a malformed CODEOWNERS", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			codeOwners(t, "rs-co-broken", "[Broken\ndocs/.* @user4\n", nil,
				"src/b.go", map[string]bool{"user4": true, "user5": true})
		})

		// a stale approval code owners mode kept counts only toward the plain required approvals, and only while the
		// mode stays code owners: not for a rule its reviewer became an approver of later, nor after a mode switch
		t.Run("Kept stale approvals are judged when counted", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			base := "rs-co-later"
			e.base(base, create("CODEOWNERS", "docs/.* @user4\n"))
			src := func(user string) []*api.ApprovalRule {
				return []*api.ApprovalRule{{Name: "src", RequiredCount: 1, Usernames: []string{user}, PathPatterns: "src/**"}}
			}
			req := NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/repo1/branch_protections", &api.CreateBranchProtectionOption{
				RuleName: base, RequiredApprovals: 1, DismissStaleApprovals: true, DismissStaleApprovalsMode: git_model.DismissApprovalsCodeOwners,
				ApprovalRules: src("user4"),
			}).AddTokenAuth(e.owner.Token)
			e.owner.Session.MakeRequest(t, req, http.StatusCreated)
			index := e.pr(base, create("docs/a.md", "a"), create("src/b.go", "b"))
			e.settle()
			e.approve("user5", index)
			e.setFile("head-"+base, "src/b.go", "changed")
			e.settle()
			require.Equal(t, map[string]bool{"user5": false}, e.dismissed(index), "user5 owns none of the changed files")

			statuses := func() map[string]*api.PullApprovalRule {
				m := map[string]*api.PullApprovalRule{}
				for _, s := range e.approvals(index) {
					m[s.Name] = s
				}
				return m
			}
			patch := func(opt api.EditBranchProtectionOption) {
				req := NewRequestWithJSON(t, "PATCH", "/api/v1/repos/user2/repo1/branch_protections/"+base, &opt).AddTokenAuth(e.owner.Token)
				e.owner.Session.MakeRequest(t, req, http.StatusOK)
			}
			assert.EqualValues(t, 1, statuses()["Default"].Granted, "the kept approval counts toward the required approvals")

			// the reviewer's repro: user5 becomes the src approver after their approval went stale
			patch(api.EditBranchProtectionOption{ApprovalRules: src("user5")})
			got := statuses()
			assert.False(t, got["src"].Satisfied, "an approval of the old src doesn't satisfy src")
			assert.EqualValues(t, 1, got["Default"].Granted)

			// a switch to the default mode stops counting it without a sweep
			diff := git_model.DismissApprovalsDiffChanged
			patch(api.EditBranchProtectionOption{DismissStaleApprovalsMode: &diff})
			assert.EqualValues(t, 0, statuses()["Default"].Granted)
		})

		t.Run("Mode is validated", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			req := NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/repo1/branch_protections", &api.CreateBranchProtectionOption{
				RuleName: "rs-invalid", DismissStaleApprovals: true, DismissStaleApprovalsMode: "sometimes",
			}).AddTokenAuth(e.owner.Token)
			e.owner.Session.MakeRequest(t, req, http.StatusUnprocessableEntity)

			e.base("rs-edit")
			e.protect("rs-edit", false)
			bad, good := "sometimes", git_model.DismissApprovalsCodeOwners
			req = NewRequestWithJSON(t, "PATCH", "/api/v1/repos/user2/repo1/branch_protections/rs-edit", &api.EditBranchProtectionOption{DismissStaleApprovalsMode: &bad}).AddTokenAuth(e.owner.Token)
			e.owner.Session.MakeRequest(t, req, http.StatusUnprocessableEntity)
			req = NewRequestWithJSON(t, "PATCH", "/api/v1/repos/user2/repo1/branch_protections/rs-edit", &api.EditBranchProtectionOption{DismissStaleApprovalsMode: &good}).AddTokenAuth(e.owner.Token)
			var bp api.BranchProtection
			DecodeJSON(t, e.owner.Session.MakeRequest(t, req, http.StatusOK), &bp)
			assert.Equal(t, good, bp.DismissStaleApprovalsMode)

			// the web form
			session := loginUser(t, "user2")
			resp := session.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/settings/branches/edit?rule_name=rs-edit"), http.StatusOK)
			NewHTMLParser(t, resp.Body).AssertElement(t, "input[name=dismiss_stale_approvals_mode][value=code_owners][checked]", true)
		})
	})
}
