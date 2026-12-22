// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	audit_model "forgejo.org/models/audit"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/services/migrations"
	"forgejo.org/services/migrations/allowlist"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBitbucketImportUnmapped imports a pull request with reviewers in every state, an outdated inline comment and a
// task, and a repository with pull request settings gitdepo doesn't map: everything unmapped is in the report, and
// nothing in it fails the repository.
func TestBitbucketImportUnmapped(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) })()
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowUnencrypted, true, func() { require.NoError(t, allowlist.Init()) })()
		ctx := t.Context()
		server := newBitbucketMock(t, nil, map[string][]string{"REV": {"app"}})
		defer server.Close()

		const base, head, missing = "65f1bf27bc3bf70f64657658635e66094edbcb4d", "985f0301dba5e7b34be866819cd15ad3d8f508ee", "1111111111111111111111111111111111111111"
		page := func(values ...any) map[string]any { return map[string]any{"isLastPage": true, "values": values} }
		usr := func(id int, name string) map[string]any {
			return map[string]any{"id": id, "name": name, "emailAddress": name + "@example.com"}
		}
		ref := func(branch, commit string) map[string]any {
			return map[string]any{"displayId": branch, "latestCommit": commit, "repository": map[string]any{"slug": "app", "project": map[string]string{"key": "REV"}}}
		}
		comment := func(id int, author map[string]any, text, severity string) map[string]any {
			return map[string]any{"id": id, "text": text, "author": author, "severity": severity, "createdDate": 1700000100000, "updatedDate": 1700000100000}
		}
		anchor := func(line int, toHash string, orphaned bool) map[string]any {
			return map[string]any{"path": "README.md", "line": line, "lineType": "ADDED", "fileType": "TO", "toHash": toHash, "diffType": "EFFECTIVE", "orphaned": orphaned}
		}
		branch := map[string]any{"displayId": "master", "type": map[string]any{"id": "BRANCH"}}
		anyRef := map[string]any{"displayId": "ANY_REF_MATCHER_ID", "type": map[string]any{"id": "ANY_REF"}}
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
					"comment": comment(23, usr(9, "carol"), "Rename this.", "NORMAL"), "commentAnchor": anchor(2, head, false),
				},
				map[string]any{
					"id": 102, "action": "COMMENTED", "commentAction": "ADDED", "createdDate": 1700000200000, "user": usr(8, "bob"),
					"comment": comment(22, usr(8, "bob"), "Looks good overall.", "NORMAL"),
				},
			),
			"default-reviewers/1.0/projects/REV/conditions": []map[string]any{{
				"id": 2, "scope": map[string]any{"type": "PROJECT"}, "sourceRefMatcher": anyRef, "targetRefMatcher": branch,
				"reviewers": []map[string]any{usr(10, "dave")}, "reviewerGroups": []any{}, "requiredApprovals": 0,
			}},
			"default-reviewers/1.0/projects/REV/repos/app/conditions": []map[string]any{
				{
					"id": 1, "scope": map[string]any{"type": "REPOSITORY"}, "sourceRefMatcher": anyRef, "targetRefMatcher": branch,
					"reviewers": []map[string]any{usr(8, "bob")}, "reviewerGroups": []map[string]any{{"name": "developers"}}, "requiredApprovals": 1,
				},
				{ // the project's condition again: reported once, with the project
					"id": 2, "scope": map[string]any{"type": "PROJECT"}, "sourceRefMatcher": anyRef, "targetRefMatcher": branch,
					"reviewers": []map[string]any{usr(10, "dave")}, "reviewerGroups": []any{}, "requiredApprovals": 0,
				},
			},
			"required-builds/latest/projects/REV/repos/app/conditions": page(map[string]any{"id": 3, "buildParentKeys": []string{"ci-build"}, "refMatcher": branch}),
			"api/1.0/projects/REV/repos/app/settings/pull-requests": map[string]any{
				"mergeConfig": map[string]any{
					"type": "REPOSITORY", "defaultStrategy": map[string]any{"id": "squash"},
					"strategies": []map[string]any{strategy("no-ff", true), strategy("ff", true), strategy("ff-only", false), strategy("squash", true), strategy("squash-ff-only", true)},
				},
				"requiredApprovers": 1, "needsWork": true, "requiredAllTasksComplete": true,
			},
			"api/1.0/projects/REV/settings/pull-requests/git": map[string]any{
				"mergeConfig": map[string]any{"type": "DEFAULT", "defaultStrategy": map[string]any{"id": "no-ff"}, "strategies": []map[string]any{strategy("no-ff", true)}},
			},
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
		org := &organization.Organization{Name: "bbunmapped"}
		require.NoError(t, organization.CreateOrganization(audit_model.WithCLI(ctx), org, user2))
		report, err := migrations.ImportBitbucket(ctx, "user2", org.Name, migrations.BitbucketImportOptions{
			Server: server.URL, Token: bitbucketTestToken, Projects: []string{"REV"}, PullRequests: true,
		})
		require.NoError(t, err)
		require.False(t, report.Blocked)

		app := findBitbucketItem(t, report, "repository", "REV/app", "")
		require.Equal(t, migrations.BitbucketCreated, app.Status, app.Reason)
		for _, c := range []struct{ kind, bitbucket string }{
			{"default_reviewers", "REV default reviewers 2: from any branch to branch master: dave, 0 approval(s)"},
			{"default_reviewers", "REV/app default reviewers 1: from any branch to branch master: bob, group developers, 1 approval(s)"},
			{"required_builds", "REV/app required builds 3: ci-build on branch master"},
			{"merge_strategies", "REV/app merge strategies no-ff, ff, squash, squash-ff-only, default squash"},
			{"merge_checks", `REV/app merge checks: 1 approval(s), no "needs work", all tasks resolved`},
		} {
			item := findBitbucketItem(t, report, c.kind, c.bitbucket, "")
			assert.Equal(t, migrations.BitbucketSkipped, item.Status, c.bitbucket)
			assert.Equal(t, "unmapped", item.Reason, c.bitbucket)
		}
		kinds := map[string]int{}
		for _, item := range report.Items {
			kinds[item.Kind]++
		}
		assert.Equal(t, 2, kinds["default_reviewers"], "the project's condition is listed once")
		assert.Equal(t, 1, kinds["merge_strategies"], "a project on the default configuration isn't listed")
		pr := findBitbucketItem(t, report, "pull_request", "REV/app #1", "")
		assert.Equal(t, migrations.BitbucketPartial, pr.Status)
		assert.Equal(t, "1 task(s) imported as comments, open or resolved state not kept; 1 outdated inline comment(s), shown as outdated", pr.Reason)

		repo, err := repo_model.GetRepositoryByPath(ctx, org.ID, "reviews", "app")
		require.NoError(t, err)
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
		unittest.AssertExistsAndLoadBean(t, &issues_model.Comment{IssueID: issue.ID, Type: issues_model.CommentTypeComment, Content: "Add tests first."})
	})
}
