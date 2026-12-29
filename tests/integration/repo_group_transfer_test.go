// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	asymkey_model "forgejo.org/models/asymkey"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	quota_model "forgejo.org/models/quota"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	webhook_model "forgejo.org/models/webhook"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/util"
	"forgejo.org/services/repomove"
	repo_service "forgejo.org/services/repository"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/builder"
)

// Moving a project of org3 with everything it owns to org17: only a site admin may, the preview lists what changes
// and what refuses it, and afterwards the project's rows belong to org17 and the old paths redirect.
func TestRepoGroupTransfer(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		org17 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 17})
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})

		group, err := repo_model.CreateRepoGroup(ctx, org3, "xfer", "")
		require.NoError(t, err)
		repo, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
			Name: "xfer-api", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID,
		})
		require.NoError(t, err)

		// what the project owns
		require.NoError(t, repo_service.LinkTeamToRepoGroup(ctx, admin, organization.OrgFromUser(org3), 2, group.ID))
		rule := &git_model.ProtectedBranch{
			OrgID: org3.ID, GroupID: group.ID, RuleName: "main", EnableWhitelist: true,
			WhitelistUserIDs: []int64{2, 4}, WhitelistTeamIDs: []int64{2}, EnableApprovalsWhitelist: true, ApprovalsWhitelistUserIDs: []int64{4},
		}
		require.NoError(t, db.Insert(ctx, rule))
		approval := &git_model.ApprovalRule{ProtectedBranchID: rule.ID, Name: "leads", RequiredCount: 1, TeamIDs: []int64{2}}
		require.NoError(t, db.Insert(ctx, approval))
		hook := &webhook_model.Webhook{OwnerID: org3.ID, GroupID: group.ID, URL: "http://example.com/xfer", HTTPMethod: "POST", ContentType: webhook_model.ContentTypeJSON, Type: "forgejo", Events: "{}"}
		require.NoError(t, db.Insert(ctx, hook))
		_, err = secret_model.InsertEncryptedSecret(ctx, org3.ID, group.ID, 0, "XFER_SECRET", "value")
		require.NoError(t, err)
		key, err := asymkey_model.AddOrgDeployKey(ctx, org3.ID, group.ID, "xfer-key", newOrgDeployKeyContent(t), true, false, nil, 0)
		require.NoError(t, err)
		token := &auth_model.AccessToken{OwnerType: auth_model.AccessTokenOwnerProject, OwnerID: org3.ID, GroupID: group.ID, Mode: perm.AccessModeRead, Name: "xfer-token", TokenHash: "xfer-token-hash"}
		require.NoError(t, db.Insert(ctx, token))
		// the repository's own rules name a team of org3: it leaves them, and an approval rule left without approvers
		// refuses the move
		repoRule := &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "main", EnableMergeWhitelist: true, MergeWhitelistTeamIDs: []int64{2}}
		require.NoError(t, db.Insert(ctx, repoRule))
		repoApproval := &git_model.ApprovalRule{ProtectedBranchID: repoRule.ID, Name: "reviewers", RequiredCount: 1, TeamIDs: []int64{2}}
		require.NoError(t, db.Insert(ctx, repoApproval))
		tagRule := &git_model.ProtectedTag{RepoID: repo.ID, NamePattern: "v*", AllowlistTeamIDs: []int64{2}}
		require.NoError(t, git_model.InsertProtectedTag(ctx, tagRule))
		// a member of org17: the collaboration goes, as in a transfer
		require.NoError(t, db.Insert(ctx, &repo_model.Collaboration{RepoID: repo.ID, UserID: 15, Mode: perm.AccessModeWrite}))

		ownerSession := loginUser(t, "user2")
		ownerToken := getTokenForLoggedInUser(t, ownerSession, auth_model.AccessTokenScopeWriteOrganization)
		adminSession := loginUser(t, "user1")
		adminToken := getTokenForLoggedInUser(t, adminSession, auth_model.AccessTokenScopeWriteOrganization)
		settings := fmt.Sprintf("/org/org3/groups/%d/settings", group.ID)
		apiPath := fmt.Sprintf("/api/v1/orgs/org3/projects/%d/transfer", group.ID)
		preview := func(t *testing.T, status int) *api.ProjectTransferPreview {
			t.Helper()
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", apiPath, &api.TransferProjectOption{NewOrg: "org17", DryRun: true}).AddTokenAuth(adminToken), status)
			p := &api.ProjectTransferPreview{}
			DecodeJSON(t, resp, p)
			return p
		}
		reload := func() *repo_model.Repository {
			return unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
		}

		t.Run("site admins only", func(t *testing.T) {
			resp := ownerSession.MakeRequest(t, NewRequest(t, "GET", settings), http.StatusOK)
			assert.NotContains(t, resp.Body.String(), `name="new_org"`)
			resp = adminSession.MakeRequest(t, NewRequest(t, "GET", settings), http.StatusOK)
			assert.Contains(t, resp.Body.String(), `name="new_org"`)

			ownerSession.MakeRequest(t, NewRequest(t, "GET", settings+"/transfer?new_org=org17"), http.StatusNotFound)
			ownerSession.MakeRequest(t, NewRequestWithValues(t, "POST", settings+"/transfer", map[string]string{
				"new_org": "org17", "confirm_name": "org3/xfer",
			}), http.StatusNotFound)
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiPath, &api.TransferProjectOption{NewOrg: "org17", Confirm: true}).AddTokenAuth(ownerToken), http.StatusForbidden)
			// only to an organization
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiPath, &api.TransferProjectOption{NewOrg: "user2", DryRun: true}).AddTokenAuth(adminToken), http.StatusUnprocessableEntity)
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiPath, &api.TransferProjectOption{NewOrg: "org3", DryRun: true}).AddTokenAuth(adminToken), http.StatusUnprocessableEntity)
			// the service refuses on its own too, also an owner of both organizations
			_, err := repo_service.PreviewRepoGroupTransfer(ctx, user2, group, org17)
			require.ErrorIs(t, err, util.ErrPermissionDenied)
			_, err = repo_service.TransferRepoGroup(ctx, user2, group, org17)
			require.ErrorIs(t, err, util.ErrPermissionDenied)
			assert.Equal(t, org3.ID, reload().OwnerID)
		})

		t.Run("an approval rule left without approvers refuses", func(t *testing.T) {
			p := preview(t, http.StatusConflict)
			assert.Equal(t, []*api.ProjectTransferConflict{
				{Kind: repo_service.GroupConflictApprovalRule, Name: "org3/xfer/xfer-api: main/reviewers"},
				{Kind: repo_service.GroupConflictApprovalRule, Name: "main/leads"},
			}, p.Conflicts)
			resp := adminSession.MakeRequest(t, NewRequest(t, "GET", settings+"/transfer?new_org=org17"), http.StatusOK)
			assert.Contains(t, resp.Body.String(), "would have no approvers left")
			assert.NotContains(t, resp.Body.String(), `name="confirm_name"`)
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiPath, &api.TransferProjectOption{NewOrg: "org17", Confirm: true}).AddTokenAuth(adminToken), http.StatusConflict)
			assert.Equal(t, org3.ID, reload().OwnerID)

			approval.UserIDs = []int64{2}
			_, err := db.GetEngine(ctx).ID(approval.ID).Cols("user_i_ds").Update(approval)
			require.NoError(t, err)
			repoApproval.UserIDs = []int64{2}
			_, err = db.GetEngine(ctx).ID(repoApproval.ID).Cols("user_i_ds").Update(repoApproval)
			require.NoError(t, err)
		})

		t.Run("the new organization over its quota refuses", func(t *testing.T) {
			defer test.MockVariableValue(&setting.Quota.Enabled, true)()
			_, err := quota_model.CreateRule(ctx, "xfer-deny", 0, quota_model.LimitSubjects{quota_model.LimitSubjectSizeAll})
			require.NoError(t, err)
			defer func() { require.NoError(t, quota_model.DeleteRuleByName(ctx, "xfer-deny")) }()
			qg, err := quota_model.CreateGroup(ctx, "xfer-limited")
			require.NoError(t, err)
			defer func() { require.NoError(t, quota_model.DeleteGroupByName(ctx, "xfer-limited")) }()
			require.NoError(t, qg.AddRuleByName(ctx, "xfer-deny"))
			require.NoError(t, qg.AddUserByID(ctx, org17.ID))

			p := preview(t, http.StatusConflict)
			assert.Equal(t, []*api.ProjectTransferConflict{{Kind: repo_service.GroupConflictQuota, Name: "org17"}}, p.Conflicts)
			resp := adminSession.MakeRequest(t, NewRequest(t, "GET", settings+"/transfer?new_org=org17"), http.StatusOK)
			assert.Contains(t, resp.Body.String(), "over its quota")
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiPath, &api.TransferProjectOption{NewOrg: "org17", Confirm: true}).AddTokenAuth(adminToken), http.StatusConflict)
			assert.Equal(t, org3.ID, reload().OwnerID)
		})

		t.Run("a name taken in the new organization refuses", func(t *testing.T) {
			taken, err := repo_model.CreateRepoGroup(ctx, org17, "xfer", "")
			require.NoError(t, err)
			p := preview(t, http.StatusConflict)
			assert.Equal(t, []*api.ProjectTransferConflict{{Kind: repo_service.GroupConflictNameTaken, Name: "xfer"}}, p.Conflicts)
			require.NoError(t, repo_model.DeleteRepoGroup(ctx, taken))
		})

		t.Run("preview", func(t *testing.T) {
			p := preview(t, http.StatusOK)
			assert.Empty(t, p.Conflicts)
			assert.Equal(t, []string{"org3/xfer/xfer-api"}, p.Repositories)
			assert.Equal(t, []string{"team1"}, p.LinkedTeams)
			assert.Equal(t, []*api.ProjectTransferRule{
				{RuleName: "org3/xfer/xfer-api: main", DroppedTeams: []string{"team1"}},
				{RuleName: "org3/xfer/xfer-api: tags v*", DroppedTeams: []string{"team1"}},
				{RuleName: "main", DroppedTeams: []string{"team1"}, DroppedUsers: []string{"user4"}},
			}, p.BranchRules)
			assert.Equal(t, []string{"xfer-token"}, p.RevokedTokens)
			assert.Equal(t, []string{"org3/xfer/xfer-api: user15"}, p.RemovedCollaborators)
			assert.Equal(t, map[string]int64{"branch_rules": 1, "webhooks": 1, "secrets": 1, "variables": 0, "deploy_keys": 1}, p.MovedCounts)
			assert.Equal(t, "org17", p.To)
			// nothing moved
			assert.Equal(t, org3.ID, reload().OwnerID)
			unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: token.ID, RevokedUnix: 0})

			resp := adminSession.MakeRequest(t, NewRequest(t, "GET", settings+"/transfer?new_org=org17"), http.StatusOK)
			assert.Contains(t, resp.Body.String(), `name="confirm_name"`)
			assert.Contains(t, resp.Body.String(), "xfer-token")
		})

		t.Run("confirmation", func(t *testing.T) {
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiPath, &api.TransferProjectOption{NewOrg: "org17"}).AddTokenAuth(adminToken), http.StatusUnprocessableEntity)
			adminSession.MakeRequest(t, NewRequestWithValues(t, "POST", settings+"/transfer", map[string]string{
				"new_org": "org17", "confirm_name": "org3/other",
			}), http.StatusSeeOther)
			assert.Equal(t, org3.ID, reload().OwnerID)
		})

		t.Run("move", func(t *testing.T) {
			since := auditSinceID(t)
			resp := adminSession.MakeRequest(t, NewRequestWithValues(t, "POST", settings+"/transfer", map[string]string{
				"new_org": "org17", "confirm_name": "org3/xfer",
			}), http.StatusSeeOther)
			assert.Equal(t, "/org17/xfer", resp.Header().Get("Location"))

			moved := reload()
			assert.Equal(t, org17.ID, moved.OwnerID)
			assert.Equal(t, "org17/xfer/xfer-api", moved.FullName())
			assert.Equal(t, group.ID, moved.GroupID)
			unittest.AssertExistsAndLoadBean(t, &repo_model.RepoGroup{ID: group.ID, OwnerID: org17.ID})
			unittest.AssertExistsAndLoadBean(t, &webhook_model.Webhook{ID: hook.ID, OwnerID: org17.ID, GroupID: group.ID})
			unittest.AssertExistsAndLoadBean(t, &secret_model.Secret{OwnerID: org17.ID, GroupID: group.ID, Name: "XFER_SECRET"})
			unittest.AssertExistsAndLoadBean(t, &asymkey_model.OrgDeployKey{ID: key.ID, OrgID: org17.ID, GroupID: group.ID})
			assert.NotZero(t, unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: token.ID}).RevokedUnix)
			unittest.AssertNotExistsBean(t, &organization.TeamGroup{GroupID: group.ID})
			unittest.AssertNotExistsBean(t, &organization.TeamRepo{RepoID: repo.ID, TeamID: 2})
			unittest.AssertNotExistsBean(t, &repo_model.Collaboration{RepoID: repo.ID, UserID: 15})

			stored := unittest.AssertExistsAndLoadBean(t, &git_model.ProtectedBranch{ID: rule.ID})
			assert.Equal(t, org17.ID, stored.OrgID)
			assert.Equal(t, []int64{2}, stored.WhitelistUserIDs)
			assert.Empty(t, stored.WhitelistTeamIDs)
			assert.Empty(t, stored.ApprovalsWhitelistUserIDs, "a stricter rule: nobody's approval counts")
			storedApproval := unittest.AssertExistsAndLoadBean(t, &git_model.ApprovalRule{ID: approval.ID})
			assert.Equal(t, []int64{2}, storedApproval.UserIDs)
			assert.Empty(t, storedApproval.TeamIDs)

			// the repository's own rules lost org3's team
			storedRepoRule := unittest.AssertExistsAndLoadBean(t, &git_model.ProtectedBranch{ID: repoRule.ID})
			assert.Empty(t, storedRepoRule.MergeWhitelistTeamIDs)
			storedRepoApproval := unittest.AssertExistsAndLoadBean(t, &git_model.ApprovalRule{ID: repoApproval.ID})
			assert.Empty(t, storedRepoApproval.TeamIDs)
			assert.Equal(t, []int64{2}, storedRepoApproval.UserIDs)
			assert.Empty(t, unittest.AssertExistsAndLoadBean(t, &git_model.ProtectedTag{ID: tagRule.ID}).AllowlistTeamIDs)

			// recorded in both organizations
			for _, ownerID := range []int64{org3.ID, org17.ID} {
				entry := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "org.project.transferred", OwnerID: ownerID}, builder.Expr("id > ?", since))
				assert.Equal(t, group.ID, entry.TargetID)
				assert.Contains(t, entry.Data, `"after":{"owner_id":17,"owner_name":"org17"}`)
			}
			for _, ownerID := range []int64{org3.ID, org17.ID} {
				entry := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "org.project.transferred", OwnerID: ownerID}, builder.Expr("id > ?", since))
				assert.Contains(t, entry.Data, `"teams_unlinked":1`)
			}
			repoEntry := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "repo.repository.transferred", RepoID: repo.ID}, builder.Expr("id > ?", since))
			assert.Contains(t, repoEntry.Data, `"rules_teams_dropped":2`)
			assert.Contains(t, repoEntry.Data, `"deploy_key_selections":`)
			unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "credential.access_token.deleted", TargetID: token.ID}, builder.Expr("id > ?", since))
		})

		t.Run("old paths redirect", func(t *testing.T) {
			for path, location := range map[string]string{
				"/org3/xfer":                 "/org17/xfer",
				"/org3/xfer/xfer-api":        "/org17/xfer/xfer-api",
				"/org3/xfer/xfer-api/issues": "/org17/xfer/xfer-api/issues",
			} {
				resp := MakeRequest(t, NewRequest(t, "GET", path), http.StatusMovedPermanently)
				assert.Equal(t, location, resp.Header().Get("Location"), path)
			}
			c := *u
			c.Path = "/org3/xfer/xfer-api.git"
			doGitClone(t.TempDir(), &c)(t)
		})

		t.Run("and back", func(t *testing.T) {
			back := fmt.Sprintf("/api/v1/orgs/org17/projects/%d/transfer", group.ID)
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", back, &api.TransferProjectOption{NewOrg: "org3", Confirm: true}).AddTokenAuth(adminToken), http.StatusOK)
			p := &api.ProjectTransferPreview{}
			DecodeJSON(t, resp, p)
			assert.Equal(t, "org3/xfer", p.Project.FullName)
			assert.Equal(t, org3.ID, reload().OwnerID)
			// the old path in org3 is the project's again, and org17's now redirects
			resp = MakeRequest(t, NewRequest(t, "GET", "/org17/xfer"), http.StatusMovedPermanently)
			assert.Equal(t, "/org3/xfer", resp.Header().Get("Location"))
			MakeRequest(t, NewRequest(t, "GET", "/org3/xfer"), http.StatusOK)
		})

		t.Run("legacy layout renames the directory", func(t *testing.T) {
			defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageLegacy)()
			legacy, err := repo_model.CreateRepoGroup(ctx, org3, "xfer-legacy", "")
			require.NoError(t, err)
			lrepo, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
				Name: "old-api", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: legacy.ID,
			})
			require.NoError(t, err)
			require.True(t, lrepo.IsLegacyStorage())
			oldPath := lrepo.RepoPath()

			MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/orgs/org3/projects/%d/transfer", legacy.ID),
				&api.TransferProjectOption{NewOrg: "org17", Confirm: true}).AddTokenAuth(adminToken), http.StatusOK)
			lrepo = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: lrepo.ID})
			assert.Equal(t, "org17/xfer-legacy/old-api", lrepo.FullName())
			assert.NotEqual(t, oldPath, lrepo.RepoPath())
			exists, err := util.IsDir(lrepo.RepoPath())
			require.NoError(t, err)
			assert.True(t, exists)
			exists, err = util.IsExist(oldPath)
			require.NoError(t, err)
			assert.False(t, exists)
			c := *u
			c.Path = "/org17/xfer-legacy/old-api.git"
			doGitClone(t.TempDir(), &c)(t)
		})

		t.Run("a stale project object moves the stored names", func(t *testing.T) {
			defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageLegacy)()
			stale, err := repo_model.CreateRepoGroup(ctx, org3, "xfer-stale", "")
			require.NoError(t, err)
			lrepo, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
				Name: "lr", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: stale.ID,
			})
			require.NoError(t, err)
			// renamed after the caller loaded it
			fresh := *stale
			require.NoError(t, repo_service.RenameRepoGroup(ctx, org3, &fresh, "zz-renamed"))
			require.Equal(t, "xfer-stale", stale.Name)

			_, err = repo_service.TransferRepoGroup(ctx, admin, stale, org17)
			require.NoError(t, err)
			assert.Equal(t, "zz-renamed", stale.Name)
			lrepo = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: lrepo.ID})
			assert.Equal(t, "org17/zz-renamed/lr", lrepo.FullName())
			exists, err := util.IsDir(lrepo.RepoPath())
			require.NoError(t, err)
			assert.True(t, exists)
			exists, err = util.IsExist(repo_model.GroupPath("org3", "zz-renamed"))
			require.NoError(t, err)
			assert.False(t, exists)
		})

		t.Run("a project moved meanwhile is not found", func(t *testing.T) {
			gone, err := repo_model.CreateRepoGroup(ctx, org3, "xfer-gone", "")
			require.NoError(t, err)
			goneAPI := fmt.Sprintf("/api/v1/orgs/org3/projects/%d/transfer", gone.ID)
			_, err = repo_service.TransferRepoGroup(ctx, admin, gone, org17)
			require.NoError(t, err)
			MakeRequest(t, NewRequestWithJSON(t, "POST", goneAPI, &api.TransferProjectOption{NewOrg: "org17", Confirm: true}).AddTokenAuth(adminToken), http.StatusNotFound)
			// the service called with the old organization's object
			stale := *gone
			stale.OwnerID = org3.ID
			_, err = repo_service.TransferRepoGroup(ctx, admin, &stale, org17)
			require.ErrorIs(t, err, repo_model.ErrRepoGroupNotExist)
		})
	})
}

// A transfer drops the old organization's teams from the repository's own branch and tag rules, and refuses while an
// approval rule would be left without approvers.
func TestTransferDropsOldOrgTeams(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	ctx := audit_model.WithSystem(db.DefaultContext, "test")
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	org17 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 17})
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	repo, err := repo_service.CreateRepository(ctx, admin, org3, repo_service.CreateRepoOptions{Name: "team-rules"})
	require.NoError(t, err)
	rule := &git_model.ProtectedBranch{
		RepoID: repo.ID, RuleName: "main", EnableWhitelist: true, WhitelistTeamIDs: []int64{2},
		EnableMergeWhitelist: true, MergeWhitelistTeamIDs: []int64{2}, EnableApprovalsWhitelist: true, ApprovalsWhitelistTeamIDs: []int64{2},
		DeleteAllowlistTeamIDs: []int64{2}, ForcePushAllowlistTeamIDs: []int64{2},
	}
	require.NoError(t, db.Insert(ctx, rule))
	approval := &git_model.ApprovalRule{ProtectedBranchID: rule.ID, Name: "leads", RequiredCount: 1, TeamIDs: []int64{2}}
	require.NoError(t, db.Insert(ctx, approval))
	tag := &git_model.ProtectedTag{RepoID: repo.ID, NamePattern: "v*", AllowlistTeamIDs: []int64{2}}
	require.NoError(t, git_model.InsertProtectedTag(ctx, tag))

	session := loginUser(t, "user1")
	token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
	transfer := func(status int) {
		t.Helper()
		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/team-rules/transfer", &api.TransferRepoOption{NewOwner: "org17"}).AddTokenAuth(token), status)
	}
	transfer(http.StatusUnprocessableEntity)
	require.ErrorIs(t, repo_service.TransferOwnership(ctx, admin, org17, repo, nil), git_model.ErrApprovalRuleLosesApprovers)
	assert.Equal(t, org3.ID, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID}).OwnerID)

	approval.UserIDs = []int64{2}
	_, err = db.GetEngine(ctx).ID(approval.ID).Cols("user_i_ds").Update(approval)
	require.NoError(t, err)
	transfer(http.StatusAccepted)
	assert.Equal(t, org17.ID, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID}).OwnerID)
	stored := unittest.AssertExistsAndLoadBean(t, &git_model.ProtectedBranch{ID: rule.ID})
	assert.Empty(t, stored.WhitelistTeamIDs)
	assert.Empty(t, stored.MergeWhitelistTeamIDs)
	assert.Empty(t, stored.ApprovalsWhitelistTeamIDs)
	assert.Empty(t, stored.DeleteAllowlistTeamIDs)
	assert.Empty(t, stored.ForcePushAllowlistTeamIDs)
	storedApproval := unittest.AssertExistsAndLoadBean(t, &git_model.ApprovalRule{ID: approval.ID})
	assert.Empty(t, storedApproval.TeamIDs)
	assert.Equal(t, []int64{2}, storedApproval.UserIDs)
	assert.Empty(t, unittest.AssertExistsAndLoadBean(t, &git_model.ProtectedTag{ID: tag.ID}).AllowlistTeamIDs)
}

// Moving a project to another organization with a storage provider that places shares by organization: the project
// gets a share of its own in the new organization, new repositories go there at once, and each existing repository
// gets a waiting move that Dispatch starts two at a time and holds back over the bandwidth cap.
func TestRepoGroupTransferShare(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
		defer test.MockVariableValue(&repostorage.ProjectShareFollowsOwner, func() bool { return true })()
		var enqueued []int64
		defer test.MockVariableValue(&repomove.Enqueue, func(_ context.Context, id int64) error {
			enqueued = append(enqueued, id)
			return nil
		})()
		defer test.MockVariableValue(&repomove.AfterStep, nil)()
		// the old copies are kept read-only: none, so the cleanup removes them before the test's directories go
		defer test.MockVariableValue(&setting.RepoStorage.MoveRetention, 0)()
		t.Cleanup(func() { require.NoError(t, repomove.Cleanup(db.DefaultContext)) })
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		org17 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 17})
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

		group, err := repo_model.CreateRepoGroup(ctx, org3, "xfer-share", "")
		require.NoError(t, err)
		oldShare := fmt.Sprintf("p-%d", group.ID)
		newShare := fmt.Sprintf("p-%d-o%d", group.ID, org17.ID)
		var repos []*repo_model.Repository
		for _, name := range []string{"one", "two", "three"} {
			repo, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
				Name: name, Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID,
			})
			require.NoError(t, err)
			require.Equal(t, oldShare, repo.StorageShare)
			repos = append(repos, repo)
		}

		adminSession := loginUser(t, "user1")
		adminToken := getTokenForLoggedInUser(t, adminSession, auth_model.AccessTokenScopeWriteOrganization)
		apiPath := fmt.Sprintf("/api/v1/orgs/org3/projects/%d/transfer", group.ID)

		t.Run("preview lists the data moves", func(t *testing.T) {
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", apiPath, &api.TransferProjectOption{NewOrg: "org17", DryRun: true}).AddTokenAuth(adminToken), http.StatusOK)
			p := &api.ProjectTransferPreview{}
			DecodeJSON(t, resp, p)
			assert.Equal(t, newShare, p.NewShare)
			assert.Equal(t, []string{"org3/xfer-share/one", "org3/xfer-share/three", "org3/xfer-share/two"}, p.StorageMoves)

			resp = adminSession.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/org/org3/groups/%d/settings/transfer?new_org=org17", group.ID)), http.StatusOK)
			assert.Equal(t, 3, NewHTMLParser(t, resp.Body).Find("#project-transfer-storage li").Length())
		})

		t.Run("a folder on the new share is a conflict", func(t *testing.T) {
			dir := filepath.Join(setting.RepoSharesRoot(), newShare, fmt.Sprintf("%d.git", repos[1].ID))
			require.NoError(t, os.MkdirAll(dir, os.ModePerm))
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", apiPath, &api.TransferProjectOption{NewOrg: "org17", Confirm: true}).AddTokenAuth(adminToken), http.StatusConflict)
			p := &api.ProjectTransferPreview{}
			DecodeJSON(t, resp, p)
			assert.Equal(t, []*api.ProjectTransferConflict{{Kind: repo_service.GroupConflictStorageTaken, Name: "org3/xfer-share/two"}}, p.Conflicts)
			require.NoError(t, os.Remove(dir))
		})

		t.Run("move queues the data moves", func(t *testing.T) {
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiPath, &api.TransferProjectOption{NewOrg: "org17", Confirm: true}).AddTokenAuth(adminToken), http.StatusOK)
			stored := unittest.AssertExistsAndLoadBean(t, &repo_model.RepoGroup{ID: group.ID})
			assert.Equal(t, newShare, stored.Share)
			assert.Equal(t, org17.ID, stored.OwnerID)

			moves, err := repo_model.FindRecentRepoMoves(ctx, group.ID, 10)
			require.NoError(t, err)
			require.Len(t, moves, 3)
			states := map[string]int{}
			for _, m := range moves {
				assert.Equal(t, oldShare, m.SourceShare)
				assert.Equal(t, newShare, m.TargetShare)
				states[m.State]++
			}
			// two at a time: the transfer handler dispatched them
			assert.Equal(t, map[string]int{repo_model.RepoMoveQueued: 2, repo_model.RepoMoveWaiting: 1}, states)
			assert.Len(t, enqueued, 2)
			unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "repo.storage.move_started", RepoID: repos[0].ID})
			entry := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "org.project.transferred", TargetID: group.ID})
			assert.Contains(t, entry.Data, `"share":"`+newShare+`"`)

			// nothing else starts while two run
			require.NoError(t, repomove.Dispatch(ctx))
			assert.Len(t, enqueued, 2)

			// a new repository of the project goes to the new share at once
			repo, err := repo_service.CreateRepository(ctx, user2, org17, repo_service.CreateRepoOptions{
				Name: "four", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID,
			})
			require.NoError(t, err)
			assert.Equal(t, newShare, repo.StorageShare)
		})

		t.Run("progress on the moves list", func(t *testing.T) {
			resp := adminSession.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/admin/storage/moves?project=%d", group.ID)), http.StatusOK)
			doc := NewHTMLParser(t, resp.Body)
			assert.Contains(t, doc.Find("#repo-moves-project").Text(), "org17/xfer-share")
			assert.Equal(t, 3, doc.Find("#repo-moves tbody tr").Length())
			adminSession.MakeRequest(t, NewRequest(t, "GET", "/admin/storage/moves?project=99999"), http.StatusNotFound)
		})

		t.Run("the moves run and the bandwidth cap holds back the next", func(t *testing.T) {
			for _, id := range enqueued {
				require.NoError(t, repomove.Run(t.Context(), id))
			}
			// the two copied more than an hour of 1 byte per second
			_, err := db.GetEngine(ctx).Exec("UPDATE repo_move SET bytes_copied = 4000 WHERE group_id = ?", group.ID)
			require.NoError(t, err)
			defer test.MockVariableValue(&setting.RepoStorage.ProjectMoveBandwidth, 1)()
			require.NoError(t, repomove.Dispatch(ctx))
			assert.Len(t, enqueued, 2)

			setting.RepoStorage.ProjectMoveBandwidth = 0
			require.NoError(t, repomove.Dispatch(ctx))
			require.Len(t, enqueued, 3)
			require.NoError(t, repomove.Run(t.Context(), enqueued[2]))
			for _, repo := range repos {
				repo = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
				assert.Equal(t, newShare, repo.StorageShare)
				exists, err := util.IsDir(repo.RepoPath())
				require.NoError(t, err)
				assert.True(t, exists)
			}
			c := *u
			c.Path = "/org17/xfer-share/one.git"
			doGitClone(t.TempDir(), &c)(t)
		})

		t.Run("the old share is no target any more", func(t *testing.T) {
			repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repos[0].ID})
			_, err := repomove.Start(ctx, nil, repo, oldShare, false)
			require.ErrorAs(t, err, &repomove.ErrMoveRefused{})
			assert.Equal(t, "unknown share", err.Error())
		})
	})
}

// Without a provider that places shares by organization (the local one), a moved project keeps its share and no
// data moves.
func TestRepoGroupTransferKeepsShare(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
	ctx := audit_model.WithSystem(db.DefaultContext, "test")
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	org17 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 17})
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	group, err := repo_model.CreateRepoGroup(ctx, org3, "keeps-share", "")
	require.NoError(t, err)
	repo, err := repo_service.CreateRepository(ctx, admin, org3, repo_service.CreateRepoOptions{Name: "kept", GroupID: group.ID})
	require.NoError(t, err)

	// nor with Azure Files in pool-only mode: every share is in the pool whatever its organization
	t.Run("Azure pool only", func(t *testing.T) {
		defer test.MockVariableValue(&setting.RepoStorage.Provider, "azure")()
		defer test.MockVariableValue(&setting.RepoStorage.Azure.AccountPerOrg, false)()
		p, err := repo_service.PreviewRepoGroupTransfer(ctx, admin, group, org17)
		require.NoError(t, err)
		assert.Empty(t, p.NewShare)
		assert.Empty(t, p.StorageMoves)
	})

	n, err := repo_service.TransferRepoGroup(ctx, admin, group, org17)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Empty(t, unittest.AssertExistsAndLoadBean(t, &repo_model.RepoGroup{ID: group.ID}).Share)
	moves, err := repo_model.FindRecentRepoMoves(ctx, group.ID, 10)
	require.NoError(t, err)
	assert.Empty(t, moves)
	repo = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
	assert.Equal(t, fmt.Sprintf("p-%d", group.ID), repo.StorageShare)
	exists, err := util.IsDir(repo.RepoPath())
	require.NoError(t, err)
	assert.True(t, exists)
}

// Moves a project's move queued wait for a slot. One whose repository leaves the project (root move, transfer, trash)
// is cancelled, a queued one whose repository left meanwhile is cancelled when it would start copying, a waiting one
// can be cancelled by hand, the project can't move again while they wait, and Resume only queues the running ones.
func TestRepoGroupTransferWaitingMoves(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
	defer test.MockVariableValue(&repostorage.ProjectShareFollowsOwner, func() bool { return true })()
	defer test.MockVariableValue(&setting.RepoStorage.ProjectMoveConcurrency, 1)()
	var enqueued []int64
	defer test.MockVariableValue(&repomove.Enqueue, func(_ context.Context, id int64) error {
		enqueued = append(enqueued, id)
		return nil
	})()
	defer test.MockVariableValue(&repomove.AfterStep, nil)()
	ctx := audit_model.WithSystem(db.DefaultContext, "test")
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	org17 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 17})
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})

	group, err := repo_model.CreateRepoGroup(ctx, org3, "xfer-wait", "")
	require.NoError(t, err)
	oldShare := fmt.Sprintf("p-%d", group.ID)
	var repos []*repo_model.Repository
	for _, name := range []string{"a-queued", "b-cancel", "c-root", "d-transfer", "e-trash"} {
		repo, err := repo_service.CreateRepository(ctx, admin, org3, repo_service.CreateRepoOptions{Name: "wait-" + name, GroupID: group.ID})
		require.NoError(t, err)
		repos = append(repos, repo)
	}
	n, err := repo_service.TransferRepoGroup(ctx, admin, group, org17)
	require.NoError(t, err)
	assert.Equal(t, 5, n)
	require.NoError(t, repomove.Dispatch(ctx)) // the oldest move first: the moves are queued in name order

	moveOf := func(t *testing.T, repo *repo_model.Repository) *repo_model.RepoMove {
		t.Helper()
		m := new(repo_model.RepoMove)
		has, err := db.GetEngine(ctx).Where("repo_id = ?", repo.ID).OrderBy("id DESC").Get(m)
		require.NoError(t, err)
		require.True(t, has)
		return m
	}
	// the move ended as cancelled with the reason, recorded, and the repository stays on its share
	cancelled := func(t *testing.T, repo *repo_model.Repository, reason string) {
		t.Helper()
		m := moveOf(t, repo)
		assert.Equal(t, repo_model.RepoMoveCancelled, m.State)
		assert.Equal(t, reason, m.Error)
		busy, err := repo_model.HasActiveRepoMove(ctx, repo.ID)
		require.NoError(t, err)
		assert.False(t, busy)
		assert.Equal(t, oldShare, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID}).StorageShare)
		if reason != "" {
			entry := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "repo.storage.move_cancelled", RepoID: repo.ID})
			assert.Contains(t, entry.Data, reason)
		}
		exists, err := util.IsExist(m.TargetPath())
		require.NoError(t, err)
		assert.False(t, exists)
	}
	reload := func(repo *repo_model.Repository) *repo_model.Repository {
		return unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
	}

	t.Run("one copies, the others wait", func(t *testing.T) {
		require.Equal(t, []int64{moveOf(t, repos[0]).ID}, enqueued)
		assert.Equal(t, repo_model.RepoMoveQueued, moveOf(t, repos[0]).State)
		for _, repo := range repos[1:] {
			assert.Equal(t, repo_model.RepoMoveWaiting, moveOf(t, repo).State)
		}
		// a waiting move touches nothing yet: gc, fsck, pruning and pushes go on as usual
		running, err := repo_model.HasRunningRepoMove(ctx, repos[1].ID)
		require.NoError(t, err)
		assert.False(t, running)
		running, err = repo_model.HasRunningRepoMove(ctx, repos[0].ID)
		require.NoError(t, err)
		assert.True(t, running)
	})

	t.Run("the project can't move again while they wait", func(t *testing.T) {
		moved := unittest.AssertExistsAndLoadBean(t, &repo_model.RepoGroup{ID: group.ID})
		preview, err := repo_service.PreviewRepoGroupTransfer(ctx, admin, moved, org3)
		require.NoError(t, err)
		assert.Contains(t, preview.Conflicts, repo_service.GroupTransferConflict{Kind: repo_service.GroupConflictRepoBusy, Name: "org17/xfer-wait/wait-e-trash"})
		_, err = repo_service.TransferRepoGroup(ctx, admin, moved, org3)
		require.ErrorIs(t, err, repo_service.ErrGroupTransferConflict)
	})

	t.Run("Resume queues only the running moves", func(t *testing.T) {
		enqueued = nil
		defer test.MockVariableValue(&repomove.Enqueue, func(_ context.Context, id int64) error {
			enqueued = append(enqueued, id)
			return queue.ErrAlreadyInQueue
		})()
		require.NoError(t, repomove.Resume(ctx))
		assert.Equal(t, []int64{moveOf(t, repos[0]).ID}, enqueued)
		assert.Equal(t, repo_model.RepoMoveWaiting, moveOf(t, repos[1]).State)
	})

	t.Run("a waiting move can be cancelled", func(t *testing.T) {
		m, err := repomove.Cancel(ctx, repos[1], moveOf(t, repos[1]).ID)
		require.NoError(t, err)
		require.NoError(t, repomove.Run(t.Context(), m.ID))
		cancelled(t, repos[1], "")
		// its slot is free: the repository can be moved again
		_, err = repomove.Start(ctx, nil, reload(repos[1]), fmt.Sprintf("o-%d-direct", org17.ID), false)
		require.NoError(t, err)
	})

	t.Run("a move to the root cancels it", func(t *testing.T) {
		require.NoError(t, repo_service.MoveRepository(ctx, admin, reload(repos[2]), 0))
		cancelled(t, repos[2], "the repository left the project")
	})

	t.Run("a transfer cancels it", func(t *testing.T) {
		require.NoError(t, repo_service.TransferOwnership(ctx, admin, org3, reload(repos[3]), nil))
		cancelled(t, repos[3], "the repository went to another owner")
	})

	t.Run("the trash cancels it", func(t *testing.T) {
		require.NoError(t, repo_service.TrashRepository(ctx, admin, reload(repos[4])))
		cancelled(t, repos[4], "the repository went to the trash")
	})

	t.Run("a queued move whose repository left is cancelled when it starts", func(t *testing.T) {
		require.NoError(t, repo_service.MoveRepository(ctx, admin, reload(repos[0]), 0))
		m := moveOf(t, repos[0])
		require.Equal(t, repo_model.RepoMoveQueued, m.State)
		require.NoError(t, repomove.Run(t.Context(), m.ID))
		cancelled(t, repos[0], "the repository left the project")
	})
}

// notReadyProvider is the local provider with some shares still being prepared, as a new Azure account would be, and
// some that can never be (broken).
type notReadyProvider struct {
	repostorage.Provider
	notReady map[string]bool
	broken   map[string]error
}

func (p notReadyProvider) CreateShare(ctx context.Context, share string) error {
	if p.notReady[share] {
		return repostorage.ErrShareNotReady{Share: share}
	}
	if err := p.broken[share]; err != nil {
		return err
	}
	return p.Provider.CreateShare(ctx, share)
}

// A project's moves take a slot only once their target share is ready: while one project's new share is being
// prepared, its moves wait and another project's moves get the slot. A move whose target can never be ready fails.
func TestRepoGroupTransferShareNotReady(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
	defer test.MockVariableValue(&repostorage.ProjectShareFollowsOwner, func() bool { return true })()
	defer test.MockVariableValue(&setting.RepoStorage.ProjectMoveConcurrency, 1)()
	var enqueued []int64
	defer test.MockVariableValue(&repomove.Enqueue, func(_ context.Context, id int64) error {
		enqueued = append(enqueued, id)
		return nil
	})()
	ctx := audit_model.WithSystem(db.DefaultContext, "test")
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	org17 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 17})
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	moveOf := func(t *testing.T, repo *repo_model.Repository) *repo_model.RepoMove {
		t.Helper()
		m := new(repo_model.RepoMove)
		has, err := db.GetEngine(ctx).Where("repo_id = ?", repo.ID).OrderBy("id DESC").Get(m)
		require.NoError(t, err)
		require.True(t, has)
		return m
	}
	var repos []*repo_model.Repository
	var shares []string
	for _, name := range []string{"gone", "slow", "fast"} {
		group, err := repo_model.CreateRepoGroup(ctx, org3, "xfer-"+name, "")
		require.NoError(t, err)
		repo, err := repo_service.CreateRepository(ctx, admin, org3, repo_service.CreateRepoOptions{Name: name, GroupID: group.ID})
		require.NoError(t, err)
		_, err = repo_service.TransferRepoGroup(ctx, admin, group, org17)
		require.NoError(t, err)
		repos = append(repos, repo)
		shares = append(shares, fmt.Sprintf("p-%d-o%d", group.ID, org17.ID))
	}

	gone, slow, fast := repos[0], repos[1], repos[2]
	p := notReadyProvider{
		Provider: repostorage.GetProvider(),
		notReady: map[string]bool{shares[1]: true},
		broken:   map[string]error{shares[0]: errors.New("its project or owner no longer exists")},
	}
	repostorage.RegisterProvider("test-not-ready", p)
	defer test.MockVariableValue(&setting.RepoStorage.Provider, "test-not-ready")()

	require.NoError(t, repomove.Dispatch(ctx))
	failed := moveOf(t, gone)
	assert.Equal(t, repo_model.RepoMoveFailed, failed.State, "its share can never be ready: it fails, as a copy would")
	assert.Equal(t, "prepare the target: its project or owner no longer exists", failed.Error)
	assert.NotZero(t, failed.Finished)
	unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "repo.storage.move_failed", RepoID: gone.ID})
	busy, err := repo_model.HasActiveRepoMove(ctx, gone.ID)
	require.NoError(t, err)
	assert.False(t, busy, "the repository can be moved again")
	assert.Equal(t, repo_model.RepoMoveWaiting, moveOf(t, slow).State, "its share isn't ready: it takes no slot")
	assert.Equal(t, []int64{moveOf(t, fast).ID}, enqueued, "the other project's move gets the slot")
	assert.Equal(t, repo_model.RepoMoveQueued, moveOf(t, fast).State)

	// once the share is ready, the next pass starts it (here after the other move ended)
	p.notReady[shares[1]] = false
	m := moveOf(t, fast)
	_, err = repomove.Cancel(ctx, fast, m.ID)
	require.NoError(t, err)
	require.NoError(t, repomove.Run(t.Context(), m.ID))
	enqueued = nil
	require.NoError(t, repomove.Dispatch(ctx))
	assert.Equal(t, []int64{moveOf(t, slow).ID}, enqueued)
	assert.Equal(t, repo_model.RepoMoveQueued, moveOf(t, slow).State)
}

// A project's move to another organization takes its grants to reference a vault with it nowhere: the project's and
// its repositories' grants are deleted, and the project's entry counts them.
func TestRepoGroupTransferDeletesSecretReferenceGrants(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	ctx := audit_model.WithSystem(db.DefaultContext, "test")
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	org17 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 17})
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	group, err := repo_model.CreateRepoGroup(ctx, org3, "granted", "")
	require.NoError(t, err)
	repo, err := repo_service.CreateRepository(ctx, admin, org3, repo_service.CreateRepoOptions{Name: "granted-repo", GroupID: group.ID})
	require.NoError(t, err)
	grant := func(groupID, repoID int64) *secret_model.ReferenceGrant {
		g := &secret_model.ReferenceGrant{ConnectionID: 1, Vault: "https://kv1.vault.azure.net", SecretPattern: "db-*", OwnerID: org3.ID, GroupID: groupID, RepoID: repoID}
		require.NoError(t, db.Insert(ctx, g)) // (no connection needed for the row)
		return g
	}
	projectGrant, repoGrant, orgGrant := grant(group.ID, 0), grant(group.ID, repo.ID), grant(0, 0)
	// the ticks of the project's own references go too: the new organization's owners never ticked them
	ticked := func(s *secret_model.Secret) *secret_model.ReferenceTick {
		s.Reference = &secret_model.Reference{Provider: secret_model.ProviderAzureKeyVault, ConnectionID: 1, Vault: "https://kv1.vault.azure.net", Name: "db-password"}
		require.NoError(t, db.Insert(ctx, s))
		tick := &secret_model.ReferenceTick{RepoID: repo.ID, WorkflowPath: ".forgejo/workflows/deploy.yml", JobID: "deploy", SecretID: s.ID, TickedBy: admin.ID}
		require.NoError(t, db.Insert(ctx, tick))
		return tick
	}
	projectTick := ticked(&secret_model.Secret{OwnerID: org3.ID, GroupID: group.ID, Name: "PROJECT_DB"})
	repoTick := ticked(&secret_model.Secret{RepoID: repo.ID, Name: "REPO_DB"})
	var since int64
	_, err = db.GetEngine(ctx).Table("audit_event").Select("COALESCE(MAX(id), 0)").Get(&since)
	require.NoError(t, err)

	_, err = repo_service.TransferRepoGroup(ctx, admin, group, org17)
	require.NoError(t, err)
	unittest.AssertNotExistsBean(t, &secret_model.ReferenceGrant{ID: projectGrant.ID})
	unittest.AssertNotExistsBean(t, &secret_model.ReferenceGrant{ID: repoGrant.ID})
	unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceGrant{ID: orgGrant.ID})
	var data string
	has, err := db.GetEngine(ctx).Table("audit_event").Select("data").Where("id > ? AND action = ? AND owner_id = ?", since, "org.project.transferred", org3.ID).Get(&data)
	require.NoError(t, err)
	require.True(t, has)
	assert.Contains(t, data, `"secret_reference_grants_deleted":2`)
	unittest.AssertNotExistsBean(t, &secret_model.ReferenceTick{ID: projectTick.ID})
	unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceTick{ID: repoTick.ID}) // the repository's own reference keeps its tick
	unittest.AssertExistsAndLoadBean(t, &secret_model.Secret{ID: projectTick.SecretID, OwnerID: org17.ID, GroupID: group.ID})
	assert.Contains(t, data, `"secret_reference_ticks_deleted":1`)
}
