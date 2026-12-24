// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	asymkey_model "forgejo.org/models/asymkey"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	webhook_model "forgejo.org/models/webhook"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/util"
	repo_service "forgejo.org/services/repository"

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
			require.ErrorIs(t, repo_service.TransferRepoGroup(ctx, user2, group, org17), util.ErrPermissionDenied)
			assert.Equal(t, org3.ID, reload().OwnerID)
		})

		t.Run("an approval rule left without approvers refuses", func(t *testing.T) {
			p := preview(t, http.StatusConflict)
			assert.Equal(t, []*api.ProjectTransferConflict{{Kind: repo_service.GroupConflictApprovalRule, Name: "main/leads"}}, p.Conflicts)
			resp := adminSession.MakeRequest(t, NewRequest(t, "GET", settings+"/transfer?new_org=org17"), http.StatusOK)
			assert.Contains(t, resp.Body.String(), "would have no approvers left")
			assert.NotContains(t, resp.Body.String(), `name="confirm_name"`)
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiPath, &api.TransferProjectOption{NewOrg: "org17", Confirm: true}).AddTokenAuth(adminToken), http.StatusConflict)
			assert.Equal(t, org3.ID, reload().OwnerID)

			approval.UserIDs = []int64{2}
			_, err := db.GetEngine(ctx).ID(approval.ID).Cols("user_i_ds").Update(approval)
			require.NoError(t, err)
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
			assert.Equal(t, []*api.ProjectTransferRule{{RuleName: "main", DroppedTeams: []string{"team1"}, DroppedUsers: []string{"user4"}}}, p.BranchRules)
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

			entry := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "org.project.transferred"}, builder.Expr("id > ?", since))
			assert.Equal(t, org3.ID, entry.OwnerID)
			assert.Equal(t, group.ID, entry.TargetID)
			unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "repo.repository.transferred", RepoID: repo.ID}, builder.Expr("id > ?", since))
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
	})
}
