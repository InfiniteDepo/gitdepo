// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"strconv"
	"testing"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	migrations_allowlist "forgejo.org/services/migrations/allowlist"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/builder"
)

// defaultProtection returns the default branch protection of the repository owner/name, nil if it has none.
func defaultProtection(t *testing.T, owner, name string) (*repo_model.Repository, *git_model.ProtectedBranch) {
	t.Helper()
	repo, err := repo_model.GetRepositoryByOwnerAndName(db.DefaultContext, owner, name)
	require.NoError(t, err)
	pb, has, err := db.Get[git_model.ProtectedBranch](db.DefaultContext, builder.Eq{"repo_id": repo.ID, "default_branch_protection": true})
	require.NoError(t, err)
	if !has {
		return repo, nil
	}
	return repo, pb
}

func gitPush(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	_, stderr, err := git.NewCommand(git.DefaultContext, "push").AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{Dir: dir})
	return stderr, err
}

func TestDefaultBranchProtection(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		defer test.MockVariableValue(&setting.Repository.DefaultBranchProtection, true)()
		defer test.MockVariableValue(&setting.Migrations.AllowLocalNetworks, true)()
		defer test.MockVariableValue(&setting.Migrations.AllowUnencrypted, true)()
		require.NoError(t, migrations_allowlist.Init())
		bumpSettingsRevision(t) // no cached value of an earlier run
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		defer func() {
			require.NoError(t, git_model.SetOrgDefaultBranchProtection(audit_model.WithCLI(db.DefaultContext), org3, ""))
		}()

		session := loginUser(t, "user2")
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteUser)
		admin := loginUser(t, "user1")
		adminToken := getTokenForLoggedInUser(t, admin, auth_model.AccessTokenScopeWriteRepository)
		gitURL := func(path string) *url.URL {
			v := *u
			v.Path = path
			v.User = url.UserPassword("user2", userPassword)
			return &v
		}
		createRepo := func(t *testing.T, path string, opts api.CreateRepoOption) {
			t.Helper()
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/"+path, &opts).AddTokenAuth(token), http.StatusCreated)
		}

		t.Run("new repository", func(t *testing.T) {
			createRepo(t, "user/repos", api.CreateRepoOption{Name: "dbp-new", AutoInit: true, Readme: "Default"})
			repo, pb := defaultProtection(t, "user2", "dbp-new")
			require.NotNil(t, pb)
			assert.Equal(t, repo.DefaultBranch, pb.RuleName)
			assert.False(t, pb.CanPush)

			dir := t.TempDir()
			doGitClone(dir, gitURL("user2/dbp-new.git"))(t)
			doGitAddSomeCommits(dir, repo.DefaultBranch)(t)
			stderr, err := gitPush(t, dir, "origin", repo.DefaultBranch)
			require.Error(t, err, "changes go through pull requests")
			assert.Contains(t, stderr, "protected")
			_, err = gitPush(t, dir, "origin", repo.DefaultBranch+":feature")
			require.NoError(t, err, "other branches are not protected")

			// the API shows the rule as the default branch protection
			resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/dbp-new/branch_protections/"+repo.DefaultBranch).AddTokenAuth(token), http.StatusOK)
			var bp api.BranchProtection
			DecodeJSON(t, resp, &bp)
			assert.True(t, bp.DefaultBranchProtection)
		})

		t.Run("the protection follows a renamed default branch", func(t *testing.T) {
			repo, _ := defaultProtection(t, "user2", "dbp-new")
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/user2/dbp-new/settings/rename_branch", map[string]string{
				"from": repo.DefaultBranch, "to": "trunk",
			}), http.StatusSeeOther)
			repo, pb := defaultProtection(t, "user2", "dbp-new")
			assert.Equal(t, "trunk", repo.DefaultBranch)
			require.NotNil(t, pb)
			assert.Equal(t, "trunk", pb.RuleName)

			dir := t.TempDir()
			doGitClone(dir, gitURL("user2/dbp-new.git"))(t)
			doGitAddSomeCommits(dir, "trunk")(t)
			_, err := gitPush(t, dir, "origin", "trunk")
			require.Error(t, err, "the renamed branch is still protected")
		})

		t.Run("the protection follows a new default branch", func(t *testing.T) {
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/user2/dbp-new/settings/branches/", map[string]string{
				"action": "default_branch", "branch": "feature",
			}), http.StatusSeeOther)
			repo, pb := defaultProtection(t, "user2", "dbp-new")
			assert.Equal(t, "feature", repo.DefaultBranch)
			require.NotNil(t, pb)
			assert.Equal(t, "feature", pb.RuleName)
		})

		t.Run("empty repository", func(t *testing.T) {
			createRepo(t, "user/repos", api.CreateRepoOption{Name: "dbp-empty"})
			repo, pb := defaultProtection(t, "user2", "dbp-empty")
			require.NotNil(t, pb)
			assert.Equal(t, repo.DefaultBranch, pb.RuleName)

			dir := t.TempDir()
			doGitInitTestRepository(dir, git.Sha1ObjectFormat)(t)
			doGitAddRemote(dir, "origin", gitURL("user2/dbp-empty.git"))(t)
			_, err := gitPush(t, dir, "origin", "master:"+repo.DefaultBranch)
			require.NoError(t, err, "the first push creates the default branch")

			doGitAddSomeCommits(dir, "master")(t)
			stderr, err := gitPush(t, dir, "origin", "master:"+repo.DefaultBranch)
			require.Error(t, err, "then it is protected")
			assert.Contains(t, stderr, "protected")
			// rewrite the pushed commit
			_, _, err = git.NewCommand(git.DefaultContext, "reset", "--soft", "HEAD~1").RunStdString(&git.RunOpts{Dir: dir})
			require.NoError(t, err)
			_, _, err = git.NewCommand(git.DefaultContext, "commit", "--amend", "-m", "Rewritten").RunStdString(&git.RunOpts{Dir: dir})
			require.NoError(t, err)
			stderr, err = gitPush(t, dir, "--force", "origin", "master:"+repo.DefaultBranch)
			require.Error(t, err, "and can't be force-pushed")
			assert.Contains(t, stderr, "force push")
		})

		t.Run("a first push to another branch takes the protection along", func(t *testing.T) {
			createRepo(t, "user/repos", api.CreateRepoOption{Name: "dbp-empty-master", DefaultBranch: "main"})
			dir := t.TempDir()
			doGitInitTestRepository(dir, git.Sha1ObjectFormat)(t)
			doGitAddRemote(dir, "origin", gitURL("user2/dbp-empty-master.git"))(t)
			_, err := gitPush(t, dir, "origin", "master")
			require.NoError(t, err)
			repo, pb := defaultProtection(t, "user2", "dbp-empty-master")
			assert.Equal(t, "master", repo.DefaultBranch)
			require.NotNil(t, pb)
			assert.Equal(t, "master", pb.RuleName)
		})

		t.Run("migrated repository", func(t *testing.T) {
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/migrate", &api.MigrateRepoOptions{
				CloneAddr: u.String() + "user2/repo1.git", RepoOwner: "user2", RepoName: "dbp-migrated", Service: "git",
			}).AddTokenAuth(token), http.StatusCreated)
			repo, pb := defaultProtection(t, "user2", "dbp-migrated")
			assert.Equal(t, "master", repo.DefaultBranch, "the source's default branch")
			require.NotNil(t, pb)
			assert.Equal(t, "master", pb.RuleName, "the protection follows the migrated default branch")
			assert.False(t, pb.CanPush)
		})

		t.Run("forks and mirrors are not protected", func(t *testing.T) {
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/dbp-new/forks", &api.CreateForkOption{
				Name: func() *string { s := "dbp-fork"; return &s }(),
			}).AddTokenAuth(adminToken), http.StatusAccepted)
			_, pb := defaultProtection(t, "user1", "dbp-fork")
			assert.Nil(t, pb)

			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/migrate", &api.MigrateRepoOptions{
				CloneAddr: u.String() + "user2/repo1.git", RepoOwner: "user2", RepoName: "dbp-mirror", Service: "git", Mirror: true,
			}).AddTokenAuth(token), http.StatusCreated)
			_, pb = defaultProtection(t, "user2", "dbp-mirror")
			assert.Nil(t, pb)
		})

		t.Run("relax", func(t *testing.T) {
			createRepo(t, "orgs/org3/repos", api.CreateRepoOption{Name: "dbp-org", AutoInit: true, Readme: "Default"})
			_, pb := defaultProtection(t, "org3", "dbp-org")
			require.NotNil(t, pb)
			link := "/api/v1/repos/org3/dbp-org/branch_protections/" + pb.RuleName
			enablePush := true
			relax := &api.EditBranchProtectionOption{EnablePush: &enablePush}

			// the organization's owner, a repository admin, can change other settings but not relax it
			approvals := int64(1)
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", link, &api.EditBranchProtectionOption{RequiredApprovals: &approvals}).AddTokenAuth(token), http.StatusOK)
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", link, relax).AddTokenAuth(token), http.StatusForbidden)
			MakeRequest(t, NewRequest(t, "DELETE", link).AddTokenAuth(token), http.StatusForbidden)
			session.MakeRequest(t, NewRequest(t, "POST", "/org3/dbp-org/settings/branches/"+strconv.FormatInt(pb.ID, 10)+"/delete"), http.StatusOK)
			_, pb = defaultProtection(t, "org3", "dbp-org")
			require.NotNil(t, pb, "the web form can't delete it either")
			resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org3/dbp-org/settings/branches/edit", map[string]string{
				"rule_id": strconv.FormatInt(pb.ID, 10), "rule_name": "renamed", "enable_push": "all",
			}), http.StatusSeeOther)
			assert.Equal(t, "/org3/dbp-org/settings/branches/edit?rule_name="+pb.RuleName, test.RedirectURL(resp), "back to the rule as it is stored")
			_, pb = defaultProtection(t, "org3", "dbp-org")
			assert.False(t, pb.CanPush, "nor relax it")
			assert.NotEqual(t, "renamed", pb.RuleName)

			// until the site lets organization owners relax it
			admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/default-branch-protection", map[string]string{
				"enabled": "on", "org_owners_can_relax": "on",
			}), http.StatusSeeOther)
			bumpSettingsRevision(t)
			assert.True(t, setting.Config().DefaultBranchProtection.Value(db.DefaultContext).OrgOwnersCanRelax)
			since := auditMaxID(t)
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", link, relax).AddTokenAuth(token), http.StatusOK)
			data := auditData(t, auditOne(t, since, "repo.branch_protection.updated"))
			assert.Equal(t, true, data["default_branch_protection"], "the audit log shows the default branch protection was relaxed")
			assert.Equal(t, map[string]any{"can_push": true}, data["after"])
			_, pb = defaultProtection(t, "org3", "dbp-org")
			assert.True(t, pb.CanPush)

			// a site admin always can
			admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/default-branch-protection", map[string]string{"enabled": "on"}), http.StatusSeeOther)
			bumpSettingsRevision(t)
			MakeRequest(t, NewRequest(t, "DELETE", link).AddTokenAuth(token), http.StatusForbidden)
			since = auditMaxID(t)
			MakeRequest(t, NewRequest(t, "DELETE", link).AddTokenAuth(adminToken), http.StatusNoContent)
			data = auditData(t, auditOne(t, since, "repo.branch_protection.deleted"))
			assert.Equal(t, true, data["default_branch_protection"])
			_, pb = defaultProtection(t, "org3", "dbp-org")
			assert.Nil(t, pb)
		})

		t.Run("organization setting", func(t *testing.T) {
			since := auditMaxID(t)
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/branches/default_protection", map[string]string{"mode": "off"}), http.StatusSeeOther)
			data := auditData(t, auditOne(t, since, "org.default_branch_protection.changed"))
			assert.Equal(t, map[string]any{"mode": "off"}, data["after"])
			createRepo(t, "orgs/org3/repos", api.CreateRepoOption{Name: "dbp-org-off", AutoInit: true, Readme: "Default"})
			_, pb := defaultProtection(t, "org3", "dbp-org-off")
			assert.Nil(t, pb, "the organization turned it off")
			createRepo(t, "user/repos", api.CreateRepoOption{Name: "dbp-user-on", AutoInit: true, Readme: "Default"})
			_, pb = defaultProtection(t, "user2", "dbp-user-on")
			assert.NotNil(t, pb, "the site setting still protects the others")

			admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/default-branch-protection", map[string]string{}), http.StatusSeeOther)
			bumpSettingsRevision(t)
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/branches/default_protection", map[string]string{"mode": "on"}), http.StatusSeeOther)
			createRepo(t, "orgs/org3/repos", api.CreateRepoOption{Name: "dbp-org-on", AutoInit: true, Readme: "Default"})
			_, pb = defaultProtection(t, "org3", "dbp-org-on")
			assert.NotNil(t, pb, "the organization turned it on")
			createRepo(t, "user/repos", api.CreateRepoOption{Name: "dbp-user-off", AutoInit: true, Readme: "Default"})
			_, pb = defaultProtection(t, "user2", "dbp-user-off")
			assert.Nil(t, pb, "the site turned it off")

			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/branches/default_protection", map[string]string{"mode": "maybe"}), http.StatusBadRequest)
			session.MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/branches"), http.StatusOK)
			admin.MakeRequest(t, NewRequest(t, "GET", "/admin/default-branch-protection"), http.StatusOK)
			session.MakeRequest(t, NewRequest(t, "GET", "/admin/default-branch-protection"), http.StatusForbidden)
		})
	})
}
