// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/url"
	"os/exec"
	"strings"
	"testing"

	asymkey_model "forgejo.org/models/asymkey"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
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

// TestBitbucketImportUsers imports, with --import-users, the users, user groups, memberships and SSH keys of a
// project, reports its access tokens as unmapped, links an imported fork to its imported origin and keeps the head of
// a pull request from a fork that isn't imported through the target's refs/pull-requests/1/from.
func TestBitbucketImportUsers(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) })()
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowUnencrypted, true, func() { require.NoError(t, allowlist.Init()) })()
		ctx := t.Context()
		server := newBitbucketMock(t, nil, nil)
		defer server.Close()

		// a commit only the fork has: Bitbucket keeps it in the target as refs/pull-requests/1/from
		git := func(args ...string) string {
			out, err := exec.Command("git", append([]string{"-C", server.bare, "-c", "user.name=fork", "-c", "user.email=fork@example.com"}, args...)...).CombinedOutput()
			require.NoError(t, err, string(out))
			return strings.TrimSpace(string(out))
		}
		forkHead := git("commit-tree", "master^{tree}", "-p", "master", "-m", "work in a fork")
		git("update-ref", "refs/pull-requests/1/from", forkHead)
		git("update-server-info")

		page := func(values ...any) map[string]any { return map[string]any{"isLastPage": true, "values": values} }
		ids := map[string]int{"newbie": 1, "carla": 2, "jdoe": 7, "bbuser4": 4, "user5": 5}
		account := func(name, email string) map[string]any {
			return map[string]any{"id": ids[name], "name": name, "slug": name, "emailAddress": email, "active": true, "type": "NORMAL"}
		}
		newKey, _ := newTestSSHKey(t)
		user2Key := unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{ID: 1})
		ref := func(key, slug, branch, sha string) map[string]any {
			return map[string]any{"displayId": branch, "latestCommit": sha, "repository": map[string]any{"slug": slug, "project": map[string]string{"key": key}}}
		}
		master := git("rev-parse", "master")
		prs := page(map[string]any{
			"id": 1, "title": "From a fork", "state": "OPEN", "createdDate": 1700000000000, "updatedDate": 1700000000000,
			"author":  map[string]any{"user": map[string]any{"id": 7, "name": "jdoe", "active": true}},
			"fromRef": ref("~JDOE", "api", "develop", forkHead), "toRef": ref("USR", "api", "master", master),
		})
		server.pages = map[string]any{
			"api/1.0/projects": page(map[string]any{"key": "USR", "name": "Users Proj"}),
			"api/1.0/projects/USR/repos": page(
				map[string]any{"slug": "api"},
				map[string]any{"slug": "fork", "origin": map[string]any{"slug": "api", "project": map[string]any{"key": "USR"}}},
			),
			"api/1.0/admin/users": page(
				account("newbie", "newbie@example.com"), account("carla", "carla@example.com"), account("jdoe", "jdoe@example.com"),
				account("bbuser4", "user4@example.com"), account("user5", "user5@example.com"),
			),
			"api/1.0/projects/USR/permissions/users": page(
				map[string]any{"user": map[string]any{"name": "newbie", "active": true}, "permission": "PROJECT_READ"},
				map[string]any{"user": map[string]any{"name": "bbuser4", "active": true}, "permission": "PROJECT_READ"},
			),
			"api/1.0/projects/USR/permissions/groups":           page(map[string]any{"group": map[string]any{"name": "bb-team"}, "permission": "PROJECT_WRITE"}),
			"api/1.0/admin/groups/more-members?context=bb-team": page(account("carla", "carla@example.com"), account("user5", "user5@example.com")),
			"ssh/1.0/keys?user=newbie":                          page(map[string]any{"id": 1, "text": newKey, "label": "laptop"}),
			"ssh/1.0/keys?user=bbuser4":                         page(map[string]any{"id": 2, "text": user2Key.Content}),
			"access-tokens/1.0/projects/USR":                    page(map[string]any{"id": "1", "name": "ci-token"}),
			// the plan lists pull requests by the project key, the repository migration by the key of the clone URL
			"api/1.0/projects/USR/repos/fork/pull-requests": page(),
			"api/1.0/projects/usr/repos/fork/pull-requests": page(),
			"api/1.0/projects/USR/repos/api/pull-requests":  prs,
			"api/1.0/projects/usr/repos/api/pull-requests":  prs,
		}

		org := &organization.Organization{Name: "bbusers"}
		require.NoError(t, organization.CreateOrganization(audit_model.WithSystem(ctx, "test"), org, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})))
		opts := migrations.BitbucketImportOptions{Server: server.URL, Token: bitbucketTestToken, Projects: []string{"USR"}, PullRequests: true, ImportUsers: true}

		t.Run("only for a site administrator", func(t *testing.T) {
			_, err := migrations.ImportBitbucket(ctx, "user2", org.Name, opts)
			require.ErrorContains(t, err, "--import-users needs a site administrator")
		})

		status := func(report *migrations.BitbucketImportReport, kind, bitbucket string) string {
			item := findBitbucketItem(t, report, kind, bitbucket, "")
			return item.Status + " " + item.Reason
		}
		created := "planned created as a disabled placeholder: activate it, or merge it into the person's account with admin bitbucket-merge-user"
		t.Run("a dry run writes nothing", func(t *testing.T) {
			dry := opts
			dry.DryRun = true
			before := countBitbucketImportRows(t)
			report, err := migrations.ImportBitbucket(ctx, "user1", org.Name, dry)
			require.NoError(t, err)
			assert.False(t, report.Blocked)
			assert.Equal(t, before, countBitbucketImportRows(t))
			for name, want := range map[string]string{"newbie": created, "carla": created, "jdoe": created, "bbuser4": "reused matched by email", "user5": "reused matched by email"} {
				assert.Equal(t, want, status(report, "user", name), name)
			}
			assert.Equal(t, "planned ", status(report, "user_group", "bb-team"))
			assert.Equal(t, "planned ", status(report, "group_member", "bb-team: carla"))
			assert.Equal(t, "planned ", status(report, "ssh_key", "newbie key 1"))
			assert.Equal(t, "skipped existing user: keys not changed", status(report, "ssh_key", "bbuser4 key 2"), "an existing user's keys are never added")
			assert.Equal(t, "skipped unmapped: access tokens are never copied, create gitdepo tokens instead", status(report, "access_token", "USR token ci-token"))
			assert.Equal(t, "planned ", status(report, "fork", "USR/fork forked from USR/api"))
		})

		t.Run("the import", func(t *testing.T) {
			report, err := migrations.ImportBitbucket(ctx, "user1", org.Name, opts)
			require.NoError(t, err)
			require.False(t, report.Blocked)
			for _, item := range report.Items {
				assert.NotEqual(t, migrations.BitbucketFailed, item.Status, "%s %s: %s", item.Kind, item.Bitbucket, item.Reason)
			}
			for _, name := range []string{"newbie", "carla", "jdoe"} {
				assert.Equal(t, migrations.BitbucketCreated, findBitbucketItem(t, report, "user", name, "").Status, name)
				u := unittest.AssertExistsAndLoadBean(t, &user_model.User{LowerName: name})
				assert.False(t, u.IsPasswordSet(), name)
				assert.True(t, !u.IsActive && u.ProhibitLogin, "%s is a disabled placeholder", name)
				assert.Equal(t, name+"@example.com", u.Email)
				assert.False(t, unittest.AssertExistsAndLoadBean(t, &user_model.EmailAddress{UID: u.ID}).IsActivated, name)
				unittest.AssertExistsAndLoadBean(t, &user_model.BitbucketImportUser{BitbucketID: int64(ids[name]), Slug: name, UserID: u.ID})
			}
			newbie := unittest.AssertExistsAndLoadBean(t, &user_model.User{LowerName: "newbie"})
			carla := unittest.AssertExistsAndLoadBean(t, &user_model.User{LowerName: "carla"})

			// the grant of a created user, and the group with its members, linked to the project's write team
			team, err := organization.GetTeam(ctx, org.ID, "users-proj-read")
			require.NoError(t, err)
			isMember, err := organization.IsTeamMember(ctx, org.ID, team.ID, newbie.ID)
			require.NoError(t, err)
			assert.True(t, isMember)
			group, err := organization.GetUserGroupByName(ctx, "bb-team")
			require.NoError(t, err)
			for _, uid := range []int64{carla.ID, 5} {
				isMember, err := organization.IsUserGroupMember(ctx, group.ID, uid)
				require.NoError(t, err)
				assert.True(t, isMember, uid)
			}
			writeTeam, err := organization.GetTeam(ctx, org.ID, "users-proj-write")
			require.NoError(t, err)
			linked, err := organization.IsUserGroupLinkedToTeam(ctx, group.ID, writeTeam.ID)
			require.NoError(t, err)
			assert.True(t, linked)
			isMember, err = organization.IsTeamMember(ctx, org.ID, writeTeam.ID, carla.ID)
			require.NoError(t, err)
			assert.True(t, isMember, "through the user group")

			unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{OwnerID: newbie.ID, Name: "laptop", Content: newKey})
			assert.Equal(t, int64(2), unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{ID: 1}).OwnerID, "another user's key stays theirs")

			// the fork is linked to its origin
			api, err := repo_model.GetRepositoryByPath(ctx, org.ID, "users-proj", "api")
			require.NoError(t, err)
			fork, err := repo_model.GetRepositoryByPath(ctx, org.ID, "users-proj", "fork")
			require.NoError(t, err)
			assert.True(t, fork.IsFork)
			assert.Equal(t, api.ID, fork.ForkID)
			assert.Equal(t, 1, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: api.ID}).NumForks)

			// the fork pull request's head is the fork's commit, without a branch of the fork
			out, err := exec.Command("git", "-C", api.RepoPath(), "rev-parse", "refs/pull/1/head").CombinedOutput()
			require.NoError(t, err, string(out))
			assert.Equal(t, forkHead, strings.TrimSpace(string(out)))
			branches := func(path string) string {
				out, err := exec.Command("git", "-C", path, "for-each-ref", "--format=%(refname)", "refs/heads/").CombinedOutput()
				require.NoError(t, err, string(out))
				return string(out)
			}
			assert.Equal(t, branches(server.bare), branches(api.RepoPath()), "no branch from the fork")
		})

		t.Run("a second run duplicates nothing", func(t *testing.T) {
			countUsers := func() map[string]int64 {
				counts := map[string]int64{}
				for _, table := range []string{"user", "user_group", "user_group_user", "public_key", "team_user"} {
					n, err := db.GetEngine(ctx).Table(table).Count()
					require.NoError(t, err)
					counts[table] = n
				}
				return counts
			}
			before := countUsers()
			report, err := migrations.ImportBitbucket(ctx, "user1", org.Name, opts)
			require.NoError(t, err)
			assert.Equal(t, before, countUsers())
			for _, item := range report.Items {
				switch item.Kind {
				case "user", "user_group", "group_member", "ssh_key", "fork", "member", "group":
					assert.Contains(t, []string{migrations.BitbucketReused, migrations.BitbucketSkipped}, item.Status, "%s %s", item.Kind, item.Bitbucket)
				}
			}
			assert.Equal(t, "reused created by an earlier import", status(report, "user", "newbie"))
			assert.Equal(t, "reused ", status(report, "ssh_key", "newbie key 1"), "the keys of a user the import created stay in step")
		})

		t.Run("a token refused by the admin API", func(t *testing.T) {
			defer server.refused.Store(nil)
			noAdmin := "skipped the token has no admin rights in Bitbucket"
			run := func(refused ...string) *migrations.BitbucketImportReport {
				server.refused.Store(&refused)
				report, err := migrations.ImportBitbucket(ctx, "user1", org.Name, opts)
				require.NoError(t, err, "the import goes on")
				assert.False(t, report.Blocked)
				for _, item := range report.Items {
					assert.NotEqual(t, migrations.BitbucketFailed, item.Status, "%s %s: %s", item.Kind, item.Bitbucket, item.Reason)
				}
				return report
			}

			// users are listed, but user keys and group members are refused
			report := run("ssh/1.0/keys", "api/1.0/admin/groups")
			assert.Equal(t, noAdmin, status(report, "ssh_key", "user SSH keys"))
			assert.Equal(t, "reused members not imported: the token has no admin rights in Bitbucket", status(report, "user_group", "bb-team"))
			assert.Equal(t, "reused created by an earlier import", status(report, "user", "newbie"))
			assert.Equal(t, "reused ", status(report, "fork", "USR/fork forked from USR/api"))

			// the user list too: everything of the admin API is skipped
			report = run("ssh/1.0/keys", "api/1.0/admin/")
			assert.Equal(t, noAdmin, status(report, "user", "users, groups and SSH keys"))
			assert.Equal(t, "reused ", status(report, "fork", "USR/fork forked from USR/api"))
		})
	})
}
