// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/services/migrations"
	"forgejo.org/services/migrations/allowlist"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBitbucketImportConditions imports a pull request with reviewers in every state, an outdated inline comment, an
// open task and a resolved inline one, and a repository with default reviewers, required builds, merge checks, merge strategies and build statuses:
// what gitdepo has an equivalent for becomes part of the branch rules, merge styles and commit statuses, the rest is
// in the report, and nothing in it fails the repository. A second run reuses all of it.
func TestBitbucketImportConditions(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) })()
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowUnencrypted, true, func() { require.NoError(t, allowlist.Init()) })()
		ctx := t.Context()
		server := newBitbucketMock(t, nil, map[string][]string{"REV": {"app"}})
		defer server.Close()

		const base, head, missing = "65f1bf27bc3bf70f64657658635e66094edbcb4d", "985f0301dba5e7b34be866819cd15ad3d8f508ee", "1111111111111111111111111111111111111111"
		page := func(values ...any) map[string]any { return map[string]any{"isLastPage": true, "values": values} }
		usr := func(id int, name string) map[string]any {
			return map[string]any{"id": id, "name": name, "emailAddress": name + "@example.com", "active": true}
		}
		ref := func(branch, commit string) map[string]any {
			return map[string]any{"displayId": branch, "latestCommit": commit, "repository": map[string]any{"slug": "app", "project": map[string]string{"key": "REV"}}}
		}
		comment := func(id int, author map[string]any, text, severity string) map[string]any {
			c := map[string]any{"id": id, "text": text, "author": author, "severity": severity, "createdDate": 1700000100000, "updatedDate": 1700000100000}
			if severity == "BLOCKER" {
				c["state"] = "OPEN"
			}
			return c
		}
		resolved := func(c map[string]any) map[string]any {
			c["state"] = "RESOLVED"
			return c
		}
		anchor := func(line int, toHash string, orphaned bool) map[string]any {
			return map[string]any{"path": "README.md", "line": line, "lineType": "ADDED", "fileType": "TO", "toHash": toHash, "diffType": "EFFECTIVE", "orphaned": orphaned}
		}
		branch := map[string]any{"id": "refs/heads/master", "displayId": "master", "type": map[string]any{"id": "BRANCH"}}
		releaseOne := map[string]any{"id": "refs/heads/release/1.0", "displayId": "release/1.0", "type": map[string]any{"id": "BRANCH"}}
		releases := map[string]any{"id": "refs/heads/release/*", "displayId": "refs/heads/release/*", "type": map[string]any{"id": "PATTERN"}}
		anyRef := map[string]any{"id": "ANY_REF_MATCHER_ID", "displayId": "ANY_REF_MATCHER_ID", "type": map[string]any{"id": "ANY_REF"}}
		strategy := func(id string, enabled bool) map[string]any { return map[string]any{"id": id, "enabled": enabled} }
		server.pages = map[string]any{
			"api/1.0/projects": page(map[string]any{"key": "REV", "name": "Reviews"}),
			// the repository migration names the project as its clone URL does, in lower case
			"api/1.0/projects/rev/repos/app/pull-requests": page(map[string]any{
				"id": 1, "title": "Under review", "state": "OPEN", "createdDate": 1700000000000, "updatedDate": 1700000900000,
				"author": map[string]any{"user": usr(7, "alice")}, "fromRef": ref("branch2", head), "toRef": ref("master", base),
				"reviewers": []map[string]any{
					{"user": usr(8, "bob"), "status": "APPROVED"},
					{"user": usr(9, "carol"), "status": "NEEDS_WORK"},
					{"user": usr(10, "dave"), "status": "UNAPPROVED"},
					// approved, then reset by a push without an UNAPPROVED activity
					{"user": usr(11, "erin"), "status": "UNAPPROVED"},
				},
			}),
			"api/1.0/projects/rev/repos/app/pull-requests/1/activities": page( // newest first
				map[string]any{"id": 108, "action": "REVIEWED", "createdDate": 1700000800000, "user": usr(9, "carol")},
				map[string]any{"id": 107, "action": "APPROVED", "createdDate": 1700000700000, "user": usr(8, "bob")},
				map[string]any{"id": 106, "action": "APPROVED", "createdDate": 1700000600000, "user": usr(11, "erin")},
				map[string]any{
					"id": 105, "action": "COMMENTED", "commentAction": "ADDED", "createdDate": 1700000500000, "user": usr(9, "carol"),
					"comment": comment(25, usr(9, "carol"), "Add tests first.", "BLOCKER"),
				},
				map[string]any{
					"id": 104, "action": "COMMENTED", "commentAction": "ADDED", "createdDate": 1700000400000, "user": usr(9, "carol"),
					"comment": comment(24, usr(9, "carol"), "This line is gone now.", "NORMAL"), "commentAnchor": anchor(3, missing, true),
				},
				map[string]any{
					"id": 103, "action": "COMMENTED", "commentAction": "ADDED", "createdDate": 1700000300000, "user": usr(9, "carol"),
					"comment": resolved(comment(23, usr(9, "carol"), "Rename this.", "BLOCKER")), "commentAnchor": anchor(2, head, false),
				},
				map[string]any{
					"id": 102, "action": "COMMENTED", "commentAction": "ADDED", "createdDate": 1700000200000, "user": usr(8, "bob"),
					"comment": comment(22, usr(8, "bob"), "Looks good overall.", "NORMAL"),
				},
			),
			"api/1.0/projects/REV/permissions/users": page(
				map[string]any{"user": usr(4, "user4"), "permission": "PROJECT_WRITE"},
				map[string]any{"user": usr(5, "user5"), "permission": "PROJECT_WRITE"},
			),
			"default-reviewers/1.0/projects/REV/conditions": []map[string]any{{
				"id": 2, "scope": map[string]any{"type": "PROJECT"}, "sourceRefMatcher": anyRef, "targetRefMatcher": branch,
				"reviewers": []map[string]any{usr(5, "user5")}, "reviewerGroups": []any{}, "requiredApprovals": 0,
			}},
			"default-reviewers/1.0/projects/REV/repos/app/conditions": []map[string]any{
				{
					"id": 1, "scope": map[string]any{"type": "REPOSITORY"}, "sourceRefMatcher": anyRef, "targetRefMatcher": branch,
					"reviewers": []map[string]any{usr(4, "user4"), usr(5, "user5")}, "reviewerGroups": []map[string]any{{"name": "developers"}}, "requiredApprovals": 1,
				},
				{ // the project's condition again: mapped once, with the project
					"id": 2, "scope": map[string]any{"type": "PROJECT"}, "sourceRefMatcher": anyRef, "targetRefMatcher": branch,
					"reviewers": []map[string]any{usr(5, "user5")}, "reviewerGroups": []any{}, "requiredApprovals": 0,
				},
				{ // release/1.0 is also a release/* branch, whose rule would no longer apply to it
					"id": 4, "scope": map[string]any{"type": "REPOSITORY"}, "sourceRefMatcher": anyRef, "targetRefMatcher": releaseOne,
					"reviewers": []map[string]any{usr(4, "user4")}, "reviewerGroups": []any{}, "requiredApprovals": 1,
				},
				{ // nobody to map
					"id": 5, "scope": map[string]any{"type": "REPOSITORY"}, "sourceRefMatcher": anyRef, "targetRefMatcher": releases,
					"reviewers": []map[string]any{usr(9, "carol")}, "reviewerGroups": []any{}, "requiredApprovals": 0,
				},
			},
			"branch-permissions/2.0/projects/REV/repos/app/restrictions": page(map[string]any{
				"type": "read-only", "matcher": releases, "users": []any{}, "groups": []any{}, "accessKeys": []any{},
			}),
			"required-builds/latest/projects/REV/repos/app/conditions": page(
				map[string]any{"id": 3, "buildParentKeys": []string{"ci-build", "lint*"}, "refMatcher": branch},
				map[string]any{"id": 6, "buildParentKeys": []string{"ci-build"}, "refMatcher": anyRef},
			),
			"api/1.0/projects/REV/repos/app/settings/pull-requests": map[string]any{
				"mergeConfig": map[string]any{
					"type": "REPOSITORY", "defaultStrategy": map[string]any{"id": "squash"},
					"strategies": []map[string]any{strategy("no-ff", true), strategy("ff", true), strategy("ff-only", false), strategy("squash", true), strategy("squash-ff-only", true)},
				},
				"requiredApprovers": 1, "needsWork": true, "requiredAllTasksComplete": true, "requiredAllApprovers": true, "requiredSuccessfulBuilds": 2,
			},
			// gone: a branch head the repository doesn't have
			"api/1.0/projects/REV/repos/app/branches": page(ref("master", base), ref("branch2", head), ref("gone", missing)),
			"build-status/1.0/commits/" + missing:     page(map[string]any{"key": "ci-build", "state": "SUCCESSFUL"}),
			"build-status/1.0/commits/" + base: page(
				map[string]any{"key": "ci-build", "state": "SUCCESSFUL", "url": "https://ci.example.com/1", "description": "passed"},
				map[string]any{"key": "lint", "state": "FAILED", "url": "javascript:alert(1)"},
				map[string]any{"key": "odd", "state": "NOT_A_STATE"},
			),
			"build-status/1.0/commits/" + head: page(map[string]any{"key": "ci-build", "state": "INPROGRESS", "url": "https://ci.example.com/2"}),
		}

		// like Bitbucket 10 by default, git refuses Basic authentication: the token must come as a bearer
		server.gitHook.Store(new(func(w http.ResponseWriter, r *http.Request, slug string) bool {
			if r.Header.Get("Authorization") == "Bearer "+bitbucketTestToken {
				return false
			}
			w.WriteHeader(http.StatusForbidden)
			return true
		}))

		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		org := &organization.Organization{Name: "bbconditions"}
		require.NoError(t, organization.CreateOrganization(audit_model.WithCLI(ctx), org, user2))
		report, err := migrations.ImportBitbucket(ctx, "user2", org.Name, migrations.BitbucketImportOptions{
			Server: server.URL, Token: bitbucketTestToken, Projects: []string{"REV"}, PullRequests: true,
		})
		require.NoError(t, err)
		require.False(t, report.Blocked)

		app := findBitbucketItem(t, report, "repository", "REV/app", "")
		require.Equal(t, migrations.BitbucketCreated, app.Status, app.Reason)
		const repoRules = "branch rules release/*, master"
		for _, c := range []struct{ kind, bitbucket, status, name, reason string }{
			{"default_reviewers", "REV default reviewers 2: from any branch to branch master: user5, 0 approval(s)", migrations.BitbucketCreated, "master", ""},
			{"default_reviewers", "REV/app default reviewers 1: from any branch to branch master: user4, user5, group developers, 1 approval(s)", migrations.BitbucketPartial, "master", "reviewers dropped: group developers"},
			{"default_reviewers", "REV/app default reviewers 4: from any branch to branch release/1.0: user4, 1 approval(s)", migrations.BitbucketSkipped, "", "unmapped: the branch rule release/* could match the same branches, and gitdepo applies only the first matching rule of a level"},
			{"default_reviewers", "REV/app default reviewers 5: from any branch to pattern refs/heads/release/*: carol, 0 approval(s)", migrations.BitbucketSkipped, "", "unmapped: reviewers dropped: carol (no_user); no reviewer could be mapped"},
			{"required_builds", "REV/app required builds 3: ci-build, lint* on branch master", migrations.BitbucketCreated, "master", ""},
			{"required_builds", "REV/app required builds 6: ci-build on any branch", migrations.BitbucketSkipped, "", "unmapped: the branch matcher has no branch rule"},
			{
				"merge_strategies", "REV/app merge strategies no-ff, ff, squash, squash-ff-only, default squash", migrations.BitbucketPartial, "merge styles merge, squash, default squash",
				`unmapped: the merge strategy "ff" is not supported: gitdepo has no merge that fast-forwards when it can and creates a merge commit otherwise; use no-ff or ff-only; the merge strategy "squash-ff-only" is not supported: gitdepo has no squash that requires a fast-forward; use squash`,
			},
			{
				"merge_checks", `REV/app merge checks: 1 approval(s), all reviewers approve, no "needs work", all tasks resolved, 2 successful build(s)`, migrations.BitbucketPartial, repoRules,
				`"all reviewers approve" mapped to blocking on review requests, which a comment review also answers; unmapped: a number of successful builds (gitdepo requires named builds); pull requests into other branches have no merge checks`,
			},
			{"build_statuses", "REV/app build statuses", migrations.BitbucketPartial, "bbconditions/reviews/app: 3 commit status(es)", "2 left out (unknown state, unusable key or a commit not imported)"},
		} {
			item := findBitbucketItem(t, report, c.kind, c.bitbucket, "")
			assert.Equal(t, c.status, item.Status, c.bitbucket)
			assert.Equal(t, c.name, item.Name, c.bitbucket)
			assert.Equal(t, c.reason, item.Reason, c.bitbucket)
		}
		kinds := map[string]int{}
		for _, item := range report.Items {
			kinds[item.Kind]++
		}
		assert.Equal(t, 4, kinds["default_reviewers"], "the project's condition is listed once")
		assert.Equal(t, 1, kinds["merge_strategies"], "a project on the default configuration isn't listed")

		repo, err := repo_model.GetRepositoryByPath(ctx, org.ID, "reviews", "app")
		require.NoError(t, err)
		master, err := git_model.GetProtectedBranchRuleByName(ctx, repo.ID, "master")
		require.NoError(t, err)
		require.NotNil(t, master)
		assert.True(t, master.EnableStatusCheck)
		assert.Equal(t, []string{"ci-build", `lint\*`}, master.StatusCheckContexts)
		assert.EqualValues(t, 1, master.RequiredApprovals)
		assert.True(t, master.BlockOnRejectedReviews)
		assert.True(t, master.BlockOnIncompleteTasks)
		assert.True(t, master.BlockOnOfficialReviewRequests)
		approvals, err := git_model.GetApprovalRules(ctx, master.ID)
		require.NoError(t, err)
		require.Len(t, approvals, 1)
		assert.Equal(t, "Default reviewers", approvals[0].Name)
		assert.EqualValues(t, 1, approvals[0].RequiredCount)
		assert.ElementsMatch(t, []int64{4, 5}, approvals[0].UserIDs)
		assert.True(t, approvals[0].RequestReviews)
		release, err := git_model.GetProtectedBranchRuleByName(ctx, repo.ID, "release/*")
		require.NoError(t, err)
		require.NotNil(t, release)
		assert.True(t, release.EnableWhitelist, "the read-only restriction")
		assert.EqualValues(t, 1, release.RequiredApprovals, "the merge checks are on every rule of the repository")
		assert.False(t, release.EnableStatusCheck)
		unittest.AssertCount(t, &git_model.ProtectedBranch{RepoID: repo.ID}, 2)

		group, err := repo_model.GetRepoGroupByName(ctx, org.ID, "reviews")
		require.NoError(t, err)
		projectRule, err := git_model.GetOrgProtectedBranchRuleByName(ctx, org.ID, group.ID, "master")
		require.NoError(t, err)
		require.NotNil(t, projectRule)
		approvals, err = git_model.GetApprovalRules(ctx, projectRule.ID)
		require.NoError(t, err)
		require.Len(t, approvals, 1)
		assert.Equal(t, []int64{5}, approvals[0].UserIDs)
		assert.Zero(t, approvals[0].RequiredCount, "a condition that only requests reviews")

		cfg := repo.MustGetUnit(ctx, unit.TypePullRequests).PullRequestsConfig()
		assert.True(t, cfg.AllowMerge)
		assert.True(t, cfg.AllowSquash)
		assert.False(t, cfg.AllowRebase)
		assert.False(t, cfg.AllowRebaseMerge)
		assert.False(t, cfg.AllowFastForwardOnly)
		assert.Equal(t, repo_model.MergeStyleSquash, cfg.DefaultMergeStyle)

		statuses, _, err := git_model.GetLatestCommitStatus(ctx, repo.ID, base, db.ListOptionsAll)
		require.NoError(t, err)
		got := map[string]string{}
		for _, s := range statuses {
			got[s.Context] = string(s.State) + " " + s.TargetURL
		}
		assert.Equal(t, map[string]string{"ci-build": "success https://ci.example.com/1", "lint": "failure "}, got, "a URL that isn't http(s) is dropped")
		statuses, _, err = git_model.GetLatestCommitStatus(ctx, repo.ID, head, db.ListOptionsAll)
		require.NoError(t, err)
		require.Len(t, statuses, 1)
		assert.Equal(t, api.CommitStatusPending, statuses[0].State)

		pr := findBitbucketItem(t, report, "pull_request", "REV/app #1", "")
		assert.Equal(t, migrations.BitbucketPartial, pr.Status)
		assert.Equal(t, "1 outdated inline comment(s), shown as outdated", pr.Reason, "tasks are imported as tasks")

		issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{RepoID: repo.ID, Index: 1})
		reviews, err := issues_model.FindReviews(ctx, issues_model.FindReviewOptions{IssueID: issue.ID})
		require.NoError(t, err)
		states := map[string][]issues_model.ReviewType{}
		for _, r := range reviews {
			states[r.OriginalAuthor] = append(states[r.OriginalAuthor], r.Type)
		}
		assert.Equal(t, []issues_model.ReviewType{issues_model.ReviewTypeApprove}, states["bob"])
		assert.Contains(t, states["carol"], issues_model.ReviewTypeReject, "needs work is a change request")
		assert.NotContains(t, states["carol"], issues_model.ReviewTypeApprove)
		assert.Equal(t, []issues_model.ReviewType{issues_model.ReviewTypeRequest}, states["dave"], "an unapproved reviewer is requested")
		assert.Equal(t, []issues_model.ReviewType{issues_model.ReviewTypeRequest}, states["erin"], "a reset approval is dropped")

		codeComments, err := issues_model.FindComments(ctx, &issues_model.FindCommentsOptions{IssueID: issue.ID, Type: issues_model.CommentTypeCode})
		require.NoError(t, err)
		require.Len(t, codeComments, 2)
		for _, c := range codeComments {
			switch {
			case strings.Contains(c.Content, "gone"):
				assert.True(t, c.Invalidated, "outdated in Bitbucket")
				assert.Equal(t, missing, c.CommitSHA, "the anchor is kept")
				assert.NotEmpty(t, c.Patch, "its commit isn't in the repository: the patch is from the head")
			default:
				assert.False(t, c.Invalidated)
				assert.Equal(t, head, c.CommitSHA)
				assert.NotEmpty(t, c.Patch)
			}
		}
		taskComment := unittest.AssertExistsAndLoadBean(t, &issues_model.Comment{IssueID: issue.ID, Type: issues_model.CommentTypeComment, Content: "Add tests first."})
		inlineTask := unittest.AssertExistsAndLoadBean(t, &issues_model.Comment{IssueID: issue.ID, Type: issues_model.CommentTypeCode, Content: "Rename this."})
		tasks, err := issues_model.FindPullTasks(ctx, issue.ID)
		require.NoError(t, err)
		require.Len(t, tasks, 2)
		for _, task := range tasks {
			assert.Equal(t, issue.PosterID, task.AssigneeID, "assigned to the author, as a task created from a comment")
			assert.EqualValues(t, 1700000100, task.CreatedUnix)
		}
		assert.Equal(t, []any{taskComment.ID, "Add tests first.", false, taskComment.PosterID}, []any{tasks[0].CommentID, tasks[0].Content, tasks[0].IsDone, tasks[0].CreatorID})
		assert.Equal(t, []any{inlineTask.ID, "Rename this.", true, inlineTask.PosterID}, []any{tasks[1].CommentID, tasks[1].Content, tasks[1].IsDone, tasks[1].CreatorID})

		// a second run reuses all of it
		report, err = migrations.ImportBitbucket(ctx, "user2", org.Name, migrations.BitbucketImportOptions{
			Server: server.URL, Token: bitbucketTestToken, Projects: []string{"REV"}, PullRequests: true,
		})
		require.NoError(t, err)
		require.False(t, report.Blocked)
		for _, item := range report.Items {
			switch item.Kind {
			case "rule", "merge_strategies":
				assert.Equal(t, migrations.BitbucketReused, item.Status, "%s %s: %s", item.Kind, item.Bitbucket, item.Reason)
			case "default_reviewers", "required_builds", "merge_checks":
				if item.Name != "" {
					assert.Contains(t, []string{migrations.BitbucketReused, migrations.BitbucketPartial}, item.Status, "%s %s: %s", item.Kind, item.Bitbucket, item.Reason)
				}
			}
		}
		assert.Equal(t, 2, unittest.GetCount(t, &issues_model.PullTask{IssueID: issue.ID}), "no task is imported twice")

		// merge styles changed in gitdepo stay
		cfg.AllowRebase = true
		require.NoError(t, repo_service.UpdateRepositoryUnits(ctx, repo, []repo_model.RepoUnit{{RepoID: repo.ID, Type: unit.TypePullRequests, Config: cfg}}, nil))
		report, err = migrations.ImportBitbucket(ctx, "user2", org.Name, migrations.BitbucketImportOptions{
			Server: server.URL, Token: bitbucketTestToken, Projects: []string{"REV"}, PullRequests: true,
		})
		require.NoError(t, err)
		styles := findBitbucketItem(t, report, "merge_strategies", "REV/app merge strategies no-ff, ff, squash, squash-ff-only, default squash", "")
		assert.Equal(t, migrations.BitbucketSkipped, styles.Status)
		assert.Equal(t, "the repository's merge styles differ from Bitbucket's, kept as is", styles.Reason)
		repo = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
		assert.True(t, repo.MustGetUnit(ctx, unit.TypePullRequests).PullRequestsConfig().AllowRebase)
	})
}

// TestBitbucketImportConditionsOnExistingRules imports conditions onto rules gitdepo has already: the default branch
// protection of a new repository, and rules of an earlier import that a user changed since. Only the condition fields
// change: the protection keeps its settings (no permission to relax it is needed), and nothing is removed or lowered.
func TestBitbucketImportConditionsOnExistingRules(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) })()
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowUnencrypted, true, func() { require.NoError(t, allowlist.Init()) })()
		defer test.MockVariableValue(&setting.Repository.DefaultBranchProtection, true)()
		bumpSettingsRevision(t)
		ctx := t.Context()
		server := newBitbucketMock(t, nil, map[string][]string{"DEF": {"app"}, "OWN": {"web"}, "MAX": {"many"}, "OPN": {"open"}})
		defer server.Close()

		page := func(values ...any) map[string]any { return map[string]any{"isLastPage": true, "values": values} }
		usr := func(id int, name string) map[string]any {
			return map[string]any{"id": id, "name": name, "emailAddress": name + "@example.com", "active": true}
		}
		master := map[string]any{"id": "refs/heads/master", "displayId": "master", "type": map[string]any{"id": "BRANCH"}}
		releases := map[string]any{"id": "refs/heads/release/*", "displayId": "refs/heads/release/*", "type": map[string]any{"id": "PATTERN"}}
		anyRef := map[string]any{"id": "ANY_REF_MATCHER_ID", "displayId": "ANY_REF_MATCHER_ID", "type": map[string]any{"id": "ANY_REF"}}
		server.pages = map[string]any{
			"api/1.0/projects":                       page(map[string]any{"key": "DEF", "name": "Defaults"}, map[string]any{"key": "OWN", "name": "Owned"}, map[string]any{"key": "MAX", "name": "Many"}, map[string]any{"key": "OPN", "name": "Opened"}),
			"api/1.0/projects/DEF/permissions/users": page(map[string]any{"user": usr(4, "user4"), "permission": "PROJECT_WRITE"}),
			"branch-permissions/2.0/projects/DEF/repos/app/restrictions": page(map[string]any{
				"type": "read-only", "matcher": releases, "users": []any{}, "groups": []any{}, "accessKeys": []any{},
			}),
			// only a merge check: its rule on the default branch is the default branch protection
			"api/1.0/projects/DEF/repos/app/settings/pull-requests": map[string]any{"mergeConfig": map[string]any{"type": "DEFAULT"}, "requiredApprovers": 1},
		}

		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		org := &organization.Organization{Name: "bbexisting"}
		require.NoError(t, organization.CreateOrganization(audit_model.WithCLI(ctx), org, user2))
		runAs := func(t *testing.T, doer, project string) *migrations.BitbucketImportReport {
			t.Helper()
			report, err := migrations.ImportBitbucket(ctx, doer, org.Name, migrations.BitbucketImportOptions{Server: server.URL, Token: bitbucketTestToken, Projects: []string{project}})
			require.NoError(t, err)
			require.False(t, report.Blocked)
			return report
		}
		run := func(t *testing.T) *migrations.BitbucketImportReport { t.Helper(); return runAs(t, "user2", "DEF") }
		var repo *repo_model.Repository
		rule := func(t *testing.T, name string) *git_model.ProtectedBranch {
			t.Helper()
			r, err := git_model.GetProtectedBranchRuleByName(ctx, repo.ID, name)
			require.NoError(t, err)
			require.NotNil(t, r, name)
			return r
		}
		const releaseRule = "release/*"

		t.Run("onto the default branch protection of a new repository", func(t *testing.T) {
			report := run(t)
			var err error
			repo, err = repo_model.GetRepositoryByPath(ctx, org.ID, "defaults", "app")
			require.NoError(t, err)
			checks := findBitbucketItem(t, report, "merge_checks", "DEF/app merge checks: 1 approval(s)", "")
			assert.Equal(t, migrations.BitbucketCreated, checks.Status, checks.Reason)
			assert.Equal(t, "branch rules "+releaseRule+", master", checks.Name)

			m := rule(t, "master")
			assert.True(t, m.DefaultBranchProtection)
			assert.False(t, m.CanPush, "the protection's push setting stays")
			assert.False(t, m.EnableWhitelist)
			assert.EqualValues(t, 1, m.RequiredApprovals)
			unittest.AssertCount(t, &git_model.ProtectedBranch{RepoID: repo.ID}, 2)
		})

		t.Run("onto rules changed since an earlier import", func(t *testing.T) {
			// as an earlier import wrote the release rule, without conditions; then a user changed the master rule
			_, err := db.Exec(ctx, "UPDATE protected_branch SET required_approvals = 0 WHERE repo_id = ?", repo.ID)
			require.NoError(t, err)
			m := rule(t, "master")
			m.RequiredApprovals, m.EnableStatusCheck, m.StatusCheckContexts = 3, true, []string{"deploy"}
			require.NoError(t, git_model.UpdateProtectBranch(audit_model.WithCLI(ctx), repo, m, git_model.WhitelistOptions{
				ApprovalRules: []*git_model.ApprovalRule{{Name: "Security", RequiredCount: 1, RequireCodeOwners: true, UserIDs: []int64{2}}},
			}))
			// a listed approver of the code owner rule lost write access since: the import keeps the rule as stored
			_, err = db.Exec(ctx, "UPDATE approval_rule SET user_i_ds = ? WHERE protected_branch_id = ?", "[2,5]", m.ID)
			require.NoError(t, err)
			// and a user made a rule with allowlists, approvals and a check
			hotfix := &git_model.ProtectedBranch{
				RepoID: repo.ID, RuleName: "hotfix", EnableWhitelist: true, EnableMergeWhitelist: true, EnableApprovalsWhitelist: true,
				RequiredApprovals: 2, EnableStatusCheck: true, StatusCheckContexts: []string{"build"},
			}
			require.NoError(t, git_model.UpdateProtectBranch(audit_model.WithCLI(ctx), repo, hotfix, git_model.WhitelistOptions{
				UserIDs: []int64{2}, MergeUserIDs: []int64{2}, ApprovalsUserIDs: []int64{2}, ForcePushUserIDs: []int64{2},
				ApprovalRules: []*git_model.ApprovalRule{{Name: "Leads", RequiredCount: 1, UserIDs: []int64{2}}},
			}))
			// Bitbucket gained conditions on all three
			server.pages["default-reviewers/1.0/projects/DEF/repos/app/conditions"] = []map[string]any{{
				"id": 1, "scope": map[string]any{"type": "REPOSITORY"}, "sourceRefMatcher": anyRef, "targetRefMatcher": master,
				"reviewers": []map[string]any{usr(4, "user4")}, "reviewerGroups": []any{}, "requiredApprovals": 1,
			}}
			server.pages["required-builds/latest/projects/DEF/repos/app/conditions"] = page(
				map[string]any{"id": 2, "buildParentKeys": []string{"ci"}, "refMatcher": master},
				map[string]any{"id": 3, "buildParentKeys": []string{"ci"}, "refMatcher": releases},
				map[string]any{"id": 4, "buildParentKeys": []string{"ci"}, "refMatcher": map[string]any{"id": "refs/heads/hotfix", "displayId": "hotfix", "type": map[string]any{"id": "BRANCH"}}},
			)

			report := run(t)
			for _, name := range []string{"DEF/app refs/heads/release/*", "DEF/app refs/heads/master"} {
				it := findBitbucketItem(t, report, "rule", name, "")
				assert.Equal(t, migrations.BitbucketCreated, it.Status, "%s: %s", name, it.Reason)
				assert.Contains(t, it.Reason, "added to the existing rule")
			}
			for _, name := range []string{
				"DEF/app default reviewers 1: from any branch to branch master: user4, 1 approval(s)",
			} {
				it := findBitbucketItem(t, report, "default_reviewers", name, "")
				assert.Equal(t, migrations.BitbucketCreated, it.Status, it.Reason)
			}

			m = rule(t, "master")
			assert.True(t, m.DefaultBranchProtection)
			assert.False(t, m.CanPush)
			assert.EqualValues(t, 3, m.RequiredApprovals, "never lowered")
			assert.Equal(t, []string{"deploy", "ci"}, m.StatusCheckContexts)
			approvals, err := git_model.GetApprovalRules(ctx, m.ID)
			require.NoError(t, err)
			require.Len(t, approvals, 2)
			assert.Equal(t, "Security", approvals[0].Name, "kept")
			assert.True(t, approvals[0].RequireCodeOwners)
			assert.Equal(t, []int64{2, 5}, approvals[0].UserIDs, "the stored rule keeps its approvers")
			assert.Equal(t, "Default reviewers", approvals[1].Name)
			assert.Equal(t, []int64{4}, approvals[1].UserIDs)

			hf := rule(t, "hotfix")
			assert.True(t, hf.EnableWhitelist)
			assert.Equal(t, []int64{2}, hf.WhitelistUserIDs)
			assert.True(t, hf.EnableMergeWhitelist)
			assert.Equal(t, []int64{2}, hf.MergeWhitelistUserIDs)
			assert.True(t, hf.EnableApprovalsWhitelist)
			assert.Equal(t, []int64{2}, hf.ApprovalsWhitelistUserIDs)
			assert.Equal(t, []int64{2}, hf.ForcePushAllowlistUserIDs)
			assert.EqualValues(t, 2, hf.RequiredApprovals)
			assert.Equal(t, []string{"build", "ci"}, hf.StatusCheckContexts)
			approvals, err = git_model.GetApprovalRules(ctx, hf.ID)
			require.NoError(t, err)
			require.Len(t, approvals, 1)
			assert.Equal(t, "Leads", approvals[0].Name)
			assert.Equal(t, migrations.BitbucketCreated, findBitbucketItem(t, report, "required_builds", "DEF/app required builds 4: ci on branch hotfix", "").Status)

			release := rule(t, releaseRule)
			assert.True(t, release.EnableWhitelist, "the restriction stays")
			assert.EqualValues(t, 1, release.RequiredApprovals)
			assert.Equal(t, []string{"ci"}, release.StatusCheckContexts)

			// and a further run finds them all in place
			for _, item := range run(t).Items {
				switch item.Kind {
				case "rule", "default_reviewers", "required_builds", "merge_checks":
					assert.Equal(t, migrations.BitbucketReused, item.Status, "%s %s: %s", item.Kind, item.Bitbucket, item.Reason)
				}
			}
		})

		t.Run("restrictions only raise the default branch protection", func(t *testing.T) {
			restrictions := func(rs ...map[string]any) {
				values := []any{}
				for _, r := range rs {
					values = append(values, r)
				}
				server.pages["branch-permissions/2.0/projects/OWN/repos/web/restrictions"] = page(values...)
			}
			restriction := func(kind string, matcher map[string]any, users ...map[string]any) map[string]any {
				return map[string]any{"type": kind, "matcher": matcher, "users": users, "groups": []any{}, "accessKeys": []any{}}
			}
			server.pages["api/1.0/projects/OWN/repos/web/settings/pull-requests"] = map[string]any{"mergeConfig": map[string]any{"type": "DEFAULT"}, "requiredApprovers": 1}
			server.pages["default-reviewers/1.0/projects/OWN/repos/web/conditions"] = []map[string]any{{
				"id": 1, "scope": map[string]any{"type": "REPOSITORY"}, "sourceRefMatcher": anyRef, "targetRefMatcher": master,
				"reviewers": []map[string]any{usr(2, "user2")}, "reviewerGroups": []any{}, "requiredApprovals": 1,
			}}
			restrictions(restriction("read-only", master, usr(2, "user2")))

			// a new repository, imported by an organization owner who may not relax the protection
			report := runAs(t, "user2", "OWN")
			web, err := repo_model.GetRepositoryByPath(ctx, org.ID, "owned", "web")
			require.NoError(t, err)
			masterRule := func(t *testing.T) *git_model.ProtectedBranch {
				t.Helper()
				m, err := git_model.GetProtectedBranchRuleByName(ctx, web.ID, "master")
				require.NoError(t, err)
				require.NotNil(t, m)
				assert.True(t, m.DefaultBranchProtection)
				assert.False(t, m.CanPush, "nobody pushes still")
				return m
			}
			it := findBitbucketItem(t, report, "rule", "OWN/web refs/heads/master", "")
			assert.Equal(t, migrations.BitbucketPartial, it.Status, it.Reason)
			assert.Contains(t, it.Reason, "kept gitdepo's stricter setting: push")
			m := masterRule(t)
			assert.True(t, m.EnableMergeWhitelist, "Bitbucket's read-only")
			assert.Equal(t, []int64{2}, m.MergeWhitelistUserIDs)
			assert.EqualValues(t, 1, m.RequiredApprovals)
			approvals, err := git_model.GetApprovalRules(ctx, m.ID)
			require.NoError(t, err)
			require.Len(t, approvals, 1)
			assert.Equal(t, "Default reviewers", approvals[0].Name)
			assert.Equal(t, migrations.BitbucketCreated, findBitbucketItem(t, report, "default_reviewers", "OWN/web default reviewers 1: from any branch to branch master: user2, 1 approval(s)", "").Status)

			// a user makes it stricter in ways Bitbucket has no word for
			owners, err := org.GetOwnerTeam(ctx)
			require.NoError(t, err)
			m.RequireSignedCommits, m.DismissStaleApprovals, m.IgnorePusherApprovals, m.IgnoreBotApprovals = true, true, true, true
			m.BlockOnOutdatedBranch, m.BlockOnUnresolvedConversations, m.RequireMergeQueue = true, true, true
			m.EnableApprovalsWhitelist, m.ProtectedFilePatterns, m.RequiredApprovals = true, "*.lock", 3
			m.EnableStatusCheck, m.StatusCheckContexts = true, []string{"deploy"}
			require.NoError(t, git_model.UpdateProtectBranch(audit_model.WithCLI(ctx), web, m, git_model.WhitelistOptions{
				MergeUserIDs: []int64{2}, MergeTeamIDs: []int64{owners.ID}, ApprovalsUserIDs: []int64{2},
				DeleteTeamIDs: []int64{owners.ID}, ForcePushTeamIDs: []int64{owners.ID}, RelaxDefaultBranchProtection: true, // as a site admin
				ApprovalRules: append(approvals, &git_model.ApprovalRule{Name: "Security", RequiredCount: 1, UserIDs: []int64{2}}),
			}))
			_, err = db.Exec(ctx, "UPDATE protected_branch SET allowed_merge_styles = ? WHERE id = ?", `["merge"]`, m.ID)
			require.NoError(t, err)
			kept := func(t *testing.T) {
				t.Helper()
				m := masterRule(t)
				assert.True(t, m.RequireSignedCommits)
				assert.True(t, m.DismissStaleApprovals)
				assert.True(t, m.IgnorePusherApprovals)
				assert.True(t, m.IgnoreBotApprovals)
				assert.True(t, m.BlockOnOutdatedBranch)
				assert.True(t, m.BlockOnUnresolvedConversations)
				assert.True(t, m.RequireMergeQueue)
				assert.Equal(t, []string{"merge"}, m.AllowedMergeStyles)
				assert.True(t, m.EnableMergeWhitelist, "merging stays restricted")
				assert.Equal(t, []int64{2}, m.MergeWhitelistUserIDs)
				assert.Equal(t, []int64{owners.ID}, m.MergeWhitelistTeamIDs)
				assert.Equal(t, []int64{owners.ID}, m.DeleteAllowlistTeamIDs)
				assert.Equal(t, []int64{owners.ID}, m.ForcePushAllowlistTeamIDs)
				assert.True(t, m.EnableApprovalsWhitelist)
				assert.Equal(t, []int64{2}, m.ApprovalsWhitelistUserIDs)
				assert.Equal(t, "*.lock", m.ProtectedFilePatterns)
				assert.EqualValues(t, 3, m.RequiredApprovals)
				assert.Equal(t, []string{"deploy"}, m.StatusCheckContexts)
				approvals, err := git_model.GetApprovalRules(ctx, m.ID)
				require.NoError(t, err)
				require.Len(t, approvals, 2)
				assert.Equal(t, "Security", approvals[1].Name)
			}
			kept(t)

			// a re-import, by an organization owner who may not relax it and by a site admin, keeps all of it
			for _, doer := range []string{"user2", "user1"} {
				it := findBitbucketItem(t, runAs(t, doer, "OWN"), "rule", "OWN/web refs/heads/master", "")
				assert.Equal(t, migrations.BitbucketPartial, it.Status, "%s: %s", doer, it.Reason)
				assert.True(t, strings.HasSuffix(it.Reason, "kept gitdepo's stricter setting: push"), it.Reason)
				kept(t)
			}

			// Bitbucket's read-only becomes pull requests only: merging isn't opened
			restrictions(restriction("pull-request-only", master))
			it = findBitbucketItem(t, runAs(t, "user2", "OWN"), "rule", "OWN/web refs/heads/master", "")
			assert.Equal(t, migrations.BitbucketPartial, it.Status, it.Reason)
			assert.True(t, strings.HasSuffix(it.Reason, "kept gitdepo's stricter setting: merge"), it.Reason)
			kept(t)
		})

		t.Run("a default branch protection an admin opened", func(t *testing.T) {
			restrictions := "branch-permissions/2.0/projects/OPN/repos/open/restrictions"
			builds := "required-builds/latest/projects/OPN/repos/open/conditions"
			// first a pattern that also matches the default branch, where the protection applies first
			server.pages[restrictions] = page(map[string]any{
				"type": "no-deletes", "matcher": map[string]any{"id": "refs/heads/ma*", "displayId": "refs/heads/ma*", "type": map[string]any{"id": "PATTERN"}},
				"users": []any{}, "groups": []any{}, "accessKeys": []any{},
			})
			report := runAs(t, "user2", "OPN")
			it := findBitbucketItem(t, report, "rule", "OPN/open refs/heads/ma*", "")
			assert.Equal(t, migrations.BitbucketPartial, it.Status, it.Reason)
			assert.Contains(t, it.Reason, "not on the default branch master: its default branch protection applies there first")
			open, err := repo_model.GetRepositoryByPath(ctx, org.ID, "opened", "open")
			require.NoError(t, err)
			glob, err := git_model.GetProtectedBranchRuleByName(ctx, open.ID, "ma*")
			require.NoError(t, err)
			require.NoError(t, git_model.DeleteProtectedBranch(audit_model.WithCLI(ctx), open, glob.ID, true))

			// Bitbucket makes master read-only and requires a build
			server.pages[restrictions] = page(map[string]any{"type": "read-only", "matcher": master, "users": []any{}, "groups": []any{}, "accessKeys": []any{}})
			server.pages[builds] = page(map[string]any{"id": 1, "buildParentKeys": []string{"ci"}, "refMatcher": master})
			for _, doer := range []string{"user2", "user1"} { // an organization owner who may not relax it, a site admin
				m, err := git_model.GetProtectedBranchRuleByName(ctx, open.ID, "master")
				require.NoError(t, err)
				require.True(t, m.DefaultBranchProtection)
				m.CanPush, m.EnableWhitelist, m.EnableMergeWhitelist, m.EnableStatusCheck, m.StatusCheckContexts = true, false, false, false, nil
				require.NoError(t, git_model.UpdateProtectBranch(audit_model.WithCLI(ctx), open, m, git_model.WhitelistOptions{RelaxDefaultBranchProtection: true}))

				report := runAs(t, doer, "OPN")
				it := findBitbucketItem(t, report, "rule", "OPN/open refs/heads/master", "")
				assert.Equal(t, migrations.BitbucketCreated, it.Status, "%s: %s", doer, it.Reason)
				assert.Equal(t, migrations.BitbucketCreated, findBitbucketItem(t, report, "required_builds", "OPN/open required builds 1: ci on branch master", "").Status)
				m, err = git_model.GetProtectedBranchRuleByName(ctx, open.ID, "master")
				require.NoError(t, err)
				assert.True(t, m.DefaultBranchProtection)
				assert.True(t, m.CanPush)
				assert.True(t, m.EnableWhitelist, "read-only: pushes only through the (empty) allowlist")
				assert.Empty(t, m.WhitelistUserIDs)
				assert.True(t, m.EnableMergeWhitelist)
				assert.Equal(t, []string{"ci"}, m.StatusCheckContexts)

				it = findBitbucketItem(t, runAs(t, doer, "OPN"), "rule", "OPN/open refs/heads/master", "")
				assert.Equal(t, migrations.BitbucketReused, it.Status, "%s: %s", doer, it.Reason)
			}
		})

		t.Run("a rule that another rule of the level would shadow, or be shadowed by", func(t *testing.T) {
			web, err := repo_model.GetRepositoryByPath(ctx, org.ID, "owned", "web")
			require.NoError(t, err)
			blockedOn := func(t *testing.T, bitbucket, shadowing string) {
				t.Helper()
				before := countBitbucketImportRows(t)
				report, err := migrations.ImportBitbucket(ctx, "user2", org.Name, migrations.BitbucketImportOptions{Server: server.URL, Token: bitbucketTestToken, Projects: []string{"OWN"}})
				require.NoError(t, err)
				assert.True(t, report.Blocked)
				it := findBitbucketItem(t, report, "rule", bitbucket, "")
				assert.Equal(t, migrations.BitbucketConflict, it.Status)
				assert.Contains(t, it.Reason, "the existing branch rule "+shadowing+" could match the same branches")
				assert.Equal(t, before, countBitbucketImportRows(t))
			}
			rule := func(name string, canPush bool, approvals int64) *git_model.ProtectedBranch {
				r := &git_model.ProtectedBranch{RepoID: web.ID, RuleName: name, CanPush: canPush, EnableWhitelist: canPush, RequiredApprovals: approvals}
				require.NoError(t, git_model.UpdateProtectBranch(audit_model.WithCLI(ctx), web, r, git_model.WhitelistOptions{UserIDs: []int64{2}}))
				return r
			}
			branch := func(name string) map[string]any {
				return map[string]any{"id": "refs/heads/" + name, "displayId": name, "type": map[string]any{"id": "BRANCH"}}
			}
			noDeletes := func(matcher map[string]any) {
				server.pages["branch-permissions/2.0/projects/OWN/repos/web/restrictions"] = page(map[string]any{
					"type": "no-deletes", "matcher": matcher, "users": []any{}, "groups": []any{}, "accessKeys": []any{},
				})
			}

			// a plain rule would switch the stricter pattern rule off for its branch
			strict := rule("release/**", true, 2)
			noDeletes(branch("release/1.0"))
			blockedOn(t, "OWN/web refs/heads/release/1.0", "release/**")
			require.NoError(t, git_model.DeleteProtectedBranch(audit_model.WithCLI(ctx), web, strict.ID, true))

			// and an existing plain rule would switch an imported pattern rule off
			rule("release/2.0", true, 0)
			noDeletes(releases)
			blockedOn(t, "OWN/web refs/heads/release/*", "release/2.0")
			unittest.AssertNotExistsBean(t, &git_model.ProtectedBranch{RepoID: web.ID, RuleName: "release/*"})
		})

		t.Run("more default reviewer conditions than a rule has room for", func(t *testing.T) {
			var conditions []map[string]any
			for i := 1; i <= git_model.MaxApprovalRules+1; i++ {
				source := map[string]any{"id": fmt.Sprintf("refs/heads/feature/%d", i), "displayId": fmt.Sprintf("feature/%d", i), "type": map[string]any{"id": "BRANCH"}}
				conditions = append(conditions, map[string]any{
					"id": i, "scope": map[string]any{"type": "REPOSITORY"}, "sourceRefMatcher": source, "targetRefMatcher": master,
					"reviewers": []map[string]any{usr(2, "user2")}, "reviewerGroups": []any{}, "requiredApprovals": 0,
				})
			}
			server.pages["default-reviewers/1.0/projects/MAX/repos/many/conditions"] = conditions
			report := runAs(t, "user2", "MAX")
			last := findBitbucketItem(t, report, "default_reviewers", fmt.Sprintf("MAX/many default reviewers %d: from branch feature/%d to branch master: user2, 0 approval(s)", git_model.MaxApprovalRules+1, git_model.MaxApprovalRules+1), "")
			assert.Equal(t, migrations.BitbucketSkipped, last.Status)
			assert.Equal(t, fmt.Sprintf("unmapped: the branch rule master can't have more than %d approval rules", git_model.MaxApprovalRules), last.Reason)
			assert.Equal(t, migrations.BitbucketCreated, findBitbucketItem(t, report, "default_reviewers", "MAX/many default reviewers 1: from branch feature/1 to branch master: user2, 0 approval(s)", "").Status)

			many, err := repo_model.GetRepositoryByPath(ctx, org.ID, "many", "many")
			require.NoError(t, err)
			m, err := git_model.GetProtectedBranchRuleByName(ctx, many.ID, "master")
			require.NoError(t, err)
			require.NotNil(t, m)
			assert.True(t, m.DefaultBranchProtection)
			assert.False(t, m.CanPush)
			approvals, err := git_model.GetApprovalRules(ctx, m.ID)
			require.NoError(t, err)
			assert.Len(t, approvals, git_model.MaxApprovalRules)
		})
	})
}
