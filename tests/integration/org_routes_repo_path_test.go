// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"testing"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	api "forgejo.org/modules/structs"
	repo_service "forgejo.org/services/repository"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Organization tokens and organization branch rules name repositories by their path in the organization ("project/repo"
// or "repo"): a root repository of the same leaf name never stands in for a repository in a project, and every miss is
// one plain 422 that doesn't echo the name.
func TestOrgRoutesRepoPath(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	ctx := t.Context()
	sys := audit_model.WithSystem(ctx, "test")
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	group, err := repo_model.CreateRepoGroup(sys, org3, "rpproj", "")
	require.NoError(t, err)
	inProject, err := repo_service.CreateRepositoryDirectly(sys, user2, org3, repo_service.CreateRepoOptions{Name: "rpleaf", GroupID: group.ID})
	require.NoError(t, err)
	rootTwin, err := repo_service.CreateRepositoryDirectly(sys, user2, org3, repo_service.CreateRepoOptions{Name: "rpleaf"})
	require.NoError(t, err)
	org17 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 17})
	foreign, err := repo_model.CreateRepoGroup(sys, org17, "rpforeign", "")
	require.NoError(t, err)
	_, err = repo_service.CreateRepositoryDirectly(sys, user2, org17, repo_service.CreateRepoOptions{Name: "rpleaf", GroupID: foreign.ID})
	require.NoError(t, err)
	owner := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization)
	misses := [][]string{{"/rpleaf"}, {"rpproj/"}, {"a/b/c"}, {"nope/rpleaf"}, {"rpproj/nope"}, {"rpforeign/rpleaf"}, {"org3/rpleaf"}, {"rpproj/rpleaf", "nope"}}

	t.Run("organization tokens", func(t *testing.T) {
		create := func(t *testing.T, name string, repos []string, status int) *api.AccessToken {
			t.Helper()
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/tokens", api.CreateOwnedAccessTokenOption{
				Name: name, Scopes: []string{"read:repository"}, Permission: "read", Repositories: repos,
			}).AddTokenAuth(owner), status)
			if status != http.StatusCreated {
				assert.Contains(t, resp.Body.String(), "a repository is not found in the organization", repos)
				assert.NotContains(t, resp.Body.String(), repos[len(repos)-1], repos)
				return nil
			}
			var tok api.AccessToken
			DecodeJSON(t, resp, &tok)
			return &tok
		}
		tok := create(t, "rp-project", []string{"RPPROJ/rpleaf"}, http.StatusCreated)
		require.Len(t, tok.Repositories, 1)
		assert.Equal(t, "org3/rpproj/rpleaf", tok.Repositories[0].FullName)
		tok = create(t, "rp-root", []string{"rpleaf"}, http.StatusCreated)
		require.Len(t, tok.Repositories, 1)
		assert.Equal(t, "org3/rpleaf", tok.Repositories[0].FullName)

		before := unittest.GetCount(t, &auth_model.AccessToken{OwnerID: 3})
		for _, repos := range misses {
			create(t, "rp-miss", repos, http.StatusUnprocessableEntity)
		}
		assert.Equal(t, before, unittest.GetCount(t, &auth_model.AccessToken{OwnerID: 3}))
	})

	t.Run("organization branch rules", func(t *testing.T) {
		const link = "/api/v1/orgs/org3/branch_protections"
		rule := func(t *testing.T, name string, repos []string, status int) *api.OrgBranchProtection {
			t.Helper()
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", link, api.CreateOrgBranchProtectionOption{
				CreateBranchProtectionOption: api.CreateBranchProtectionOption{RuleName: name},
				ApplyToSelectedRepos:         true, Repos: repos,
			}).AddTokenAuth(owner), status)
			if status != http.StatusCreated {
				assert.Contains(t, resp.Body.String(), "a repository is not found in the organization", repos)
				assert.NotContains(t, resp.Body.String(), repos[len(repos)-1], repos)
				return nil
			}
			var out api.OrgBranchProtection
			DecodeJSON(t, resp, &out)
			return &out
		}
		ruleRepos := func(t *testing.T, name string) []int64 {
			t.Helper()
			r, err := git_model.GetOrgProtectedBranchRuleByName(ctx, 3, 0, name)
			require.NoError(t, err)
			ids, err := git_model.GetOrgProtectedBranchRuleRepoIDs(ctx, r.ID)
			require.NoError(t, err)
			return ids
		}

		got := rule(t, "rp-project", []string{"RPPROJ/rpleaf"}, http.StatusCreated)
		assert.Equal(t, []string{"rpproj/rpleaf"}, got.Repos)
		assert.Equal(t, []int64{inProject.ID}, ruleRepos(t, "rp-project"))
		got = rule(t, "rp-root", []string{"rpleaf"}, http.StatusCreated)
		assert.Equal(t, []string{"rpleaf"}, got.Repos)
		assert.Equal(t, []int64{rootTwin.ID}, ruleRepos(t, "rp-root"))

		// a GET -> PATCH round trip keeps the project repository
		var read api.OrgBranchProtection
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", link+"/"+url.PathEscape("rp-project")).AddTokenAuth(owner), http.StatusOK), &read)
		MakeRequest(t, NewRequestWithJSON(t, "PATCH", link+"/"+url.PathEscape("rp-project"), api.EditOrgBranchProtectionOption{Repos: read.Repos}).
			AddTokenAuth(owner), http.StatusOK)
		assert.Equal(t, []int64{inProject.ID}, ruleRepos(t, "rp-project"))

		for _, repos := range misses {
			rule(t, "rp-miss", repos, http.StatusUnprocessableEntity)
			resp := MakeRequest(t, NewRequestWithJSON(t, "PATCH", link+"/"+url.PathEscape("rp-project"), api.EditOrgBranchProtectionOption{Repos: repos}).
				AddTokenAuth(owner), http.StatusUnprocessableEntity)
			assert.NotContains(t, resp.Body.String(), repos[len(repos)-1], repos)
		}
		assert.Equal(t, []int64{inProject.ID}, ruleRepos(t, "rp-project"))
		r, err := git_model.GetOrgProtectedBranchRuleByName(ctx, 3, 0, "rp-miss")
		require.NoError(t, err)
		assert.Nil(t, r)
	})
}
