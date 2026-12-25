// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	repo_service "forgejo.org/services/repository"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAgentTokens covers agent service accounts (#482): organization and project tokens marked as agents, with a
// required expiry of at most 365 days, an IP allow-list, one-click disable and their audit and access-report marks.
func TestAgentTokens(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	owner := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteIssue)
	name := func() string { return fmt.Sprintf("agent-%d", tokenCounter.Add(1)) }
	in := func(days int) *time.Time {
		v := time.Now().AddDate(0, 0, days)
		return &v
	}
	create := func(t *testing.T, path string, opts api.CreateOwnedAccessTokenOption, status int) *api.AccessToken {
		t.Helper()
		resp := MakeRequest(t, NewRequestWithJSON(t, "POST", path, opts).AddTokenAuth(owner), status)
		if status != http.StatusCreated {
			return nil
		}
		var out api.AccessToken
		DecodeJSON(t, resp, &out)
		return &out
	}
	edit := func(t *testing.T, path, token string, opts api.EditOwnedAccessTokenOption, status int) *api.AccessToken {
		t.Helper()
		resp := MakeRequest(t, NewRequestWithJSON(t, "PATCH", path, opts).AddTokenAuth(token), status)
		if status != http.StatusOK {
			return nil
		}
		var out api.AccessToken
		DecodeJSON(t, resp, &out)
		return &out
	}
	use := func(t *testing.T, token string) int {
		t.Helper()
		return MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/org3/repo3").AddTokenAuth(token), NoExpectedStatus).Code
	}

	t.Run("create", func(t *testing.T) {
		since := auditMaxID(t)
		agent := create(t, "/api/v1/orgs/org3/tokens", api.CreateOwnedAccessTokenOption{
			Name: name(), Scopes: []string{"read:repository"}, Permission: "read", Agent: true, ExpiresAt: in(30), Description: "release bot",
		}, http.StatusCreated)
		assert.True(t, agent.Agent)
		assert.False(t, agent.Disabled)
		e := auditOne(t, since, "credential.access_token.created")
		assert.Equal(t, true, auditData(t, e)["after"].(map[string]any)["agent"])

		// an agent needs an expiry within 365 days, even where the instance requires none (the test inis)
		create(t, "/api/v1/orgs/org3/tokens", api.CreateOwnedAccessTokenOption{Name: name(), Scopes: []string{"read:repository"}, Permission: "read", Agent: true}, http.StatusUnprocessableEntity)
		create(t, "/api/v1/orgs/org3/tokens", api.CreateOwnedAccessTokenOption{Name: name(), Scopes: []string{"read:repository"}, Permission: "read", Agent: true, ExpiresAt: in(400)}, http.StatusUnprocessableEntity)
		create(t, "/api/v1/orgs/org3/tokens", api.CreateOwnedAccessTokenOption{Name: name(), Scopes: []string{"read:repository"}, Permission: "read", ExpiresAt: in(400)}, http.StatusCreated)
		// only organization and project tokens are agents
		create(t, "/api/v1/repos/org3/repo3/tokens", api.CreateOwnedAccessTokenOption{Name: name(), Scopes: []string{"read:repository"}, Permission: "read", Agent: true, ExpiresAt: in(30)}, http.StatusUnprocessableEntity)
		// a bad allow-list
		create(t, "/api/v1/orgs/org3/tokens", api.CreateOwnedAccessTokenOption{Name: name(), Scopes: []string{"read:repository"}, Permission: "read", AllowedIPs: []string{"example.com"}}, http.StatusUnprocessableEntity)
	})

	t.Run("actions are attributed to the agent", func(t *testing.T) {
		agent := create(t, "/api/v1/orgs/org3/tokens", api.CreateOwnedAccessTokenOption{
			Name: name(), Scopes: []string{"write:issue"}, Permission: "write", Agent: true, ExpiresAt: in(30),
		}, http.StatusCreated)
		since := auditMaxID(t)
		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/repo3/issues", api.CreateIssueOption{Title: "from an agent"}).AddTokenAuth(agent.Token), http.StatusCreated)
		var entries []*audit_model.Entry
		require.NoError(t, db.GetEngine(t.Context()).Where("id > ? AND credential_type = ? AND credential_id = ?", since, audit_model.CredentialAccessToken, agent.ID).Find(&entries))
		require.NotEmpty(t, entries)
		for _, e := range entries {
			assert.Equal(t, user_model.AccessTokenBotID(agent.ID), e.ActorID, e.Action)
			assert.Equal(t, true, auditData(t, e)["actor_agent"], e.Action)
		}
	})

	t.Run("disable and enable", func(t *testing.T) {
		agent := create(t, "/api/v1/orgs/org3/tokens", api.CreateOwnedAccessTokenOption{
			Name: name(), Scopes: []string{"read:repository"}, Permission: "read", Agent: true, ExpiresAt: in(30),
		}, http.StatusCreated)
		path := fmt.Sprintf("/api/v1/orgs/org3/tokens/%d", agent.ID)
		require.Equal(t, http.StatusOK, use(t, agent.Token))

		yes, no := true, false
		// not an owner, and another owner's path
		edit(t, path, getUserToken(t, "user4", auth_model.AccessTokenScopeWriteOrganization), api.EditOwnedAccessTokenOption{Disabled: &yes}, http.StatusForbidden)
		edit(t, fmt.Sprintf("/api/v1/repos/org3/repo3/tokens/%d", agent.ID), owner, api.EditOwnedAccessTokenOption{Disabled: &yes}, http.StatusNotFound)
		// a token can't switch tokens
		bot := create(t, "/api/v1/orgs/org3/tokens", api.CreateOwnedAccessTokenOption{Name: name(), Scopes: []string{"read:organization"}, Permission: "admin"}, http.StatusCreated)
		edit(t, path, bot.Token, api.EditOwnedAccessTokenOption{Disabled: &yes}, http.StatusForbidden)

		since := auditMaxID(t)
		out := edit(t, path, owner, api.EditOwnedAccessTokenOption{Disabled: &yes}, http.StatusOK)
		assert.True(t, out.Disabled)
		assert.Equal(t, "user2", out.DisabledBy)
		assert.NotNil(t, out.DisabledAt)
		assert.Equal(t, agent.ID, auditOne(t, since, "credential.access_token.disabled").TargetID)
		audit_model.ResetActivity()
		since = auditMaxID(t)
		assert.Equal(t, http.StatusUnauthorized, use(t, agent.Token))
		tokenRefused(t, since, agent.ID, "token_disabled")

		// access reviews show it, disabled
		var rows []*api.AccessRow
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/org3/repo3/access").AddTokenAuth(getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository)), http.StatusOK), &rows)
		found := false
		for _, r := range rows {
			if r.AccessToken != nil && r.AccessToken.ID == agent.ID {
				found = true
				assert.True(t, r.AccessToken.Agent)
				assert.True(t, r.AccessToken.Disabled)
			}
		}
		assert.True(t, found, "the access report lists the agent")

		since = auditMaxID(t)
		out = edit(t, path, owner, api.EditOwnedAccessTokenOption{Disabled: &no}, http.StatusOK)
		assert.False(t, out.Disabled)
		assert.Equal(t, agent.ID, auditOne(t, since, "credential.access_token.enabled").TargetID)
		assert.Equal(t, http.StatusOK, use(t, agent.Token))
	})

	t.Run("IP allow-list", func(t *testing.T) {
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		group, err := repo_model.CreateRepoGroup(audit_model.WithSystem(db.DefaultContext, "test"), org3, "agents", "")
		require.NoError(t, err)
		projectPath := fmt.Sprintf("/api/v1/orgs/org3/projects/%d/tokens", group.ID)
		agent := create(t, projectPath, api.CreateOwnedAccessTokenOption{
			Name: name(), Scopes: []string{"read:repository"}, Permission: "read", Agent: true, ExpiresAt: in(30), AllowedIPs: []string{"203.0.113.0/24"},
		}, http.StatusCreated)
		assert.Equal(t, []string{"203.0.113.0/24"}, agent.AllowedIPs)
		get := func(ip string) int {
			return MakeRequest(t, from(ip, NewRequest(t, "GET", "/api/v1/repos/org3/repo3").AddTokenAuth(agent.Token)), NoExpectedStatus).Code
		}
		audit_model.ResetActivity()
		since := auditMaxID(t)
		assert.Equal(t, http.StatusUnauthorized, get("198.51.100.1"))
		tokenRefused(t, since, agent.ID, "ip_not_allowed")
		assert.NotEqual(t, http.StatusUnauthorized, get("203.0.113.9"))
		// a client address that can't be read is outside any list
		resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/org3/repo3").AddTokenAuth(agent.Token), http.StatusUnauthorized)
		assert.Contains(t, resp.Body.String(), "client address not allowed")

		path := fmt.Sprintf("%s/%d", projectPath, agent.ID)
		edit(t, path, owner, api.EditOwnedAccessTokenOption{AllowedIPs: &[]string{"300.1.1.1"}}, http.StatusUnprocessableEntity)
		since = auditMaxID(t)
		out := edit(t, path, owner, api.EditOwnedAccessTokenOption{AllowedIPs: &[]string{"198.51.100.0/24", "2001:db8::/32"}}, http.StatusOK)
		assert.Equal(t, []string{"198.51.100.0/24", "2001:db8::/32"}, out.AllowedIPs)
		e := auditOne(t, since, "credential.access_token.updated")
		assert.Equal(t, []any{"203.0.113.0/24"}, auditData(t, e)["before"].(map[string]any)["allowed_ips"])
		assert.NotEqual(t, http.StatusUnauthorized, get("198.51.100.1"))
		assert.NotEqual(t, http.StatusUnauthorized, get("2001:db8::7"))
		assert.Equal(t, http.StatusUnauthorized, get("203.0.113.9"))

		out = edit(t, path, owner, api.EditOwnedAccessTokenOption{AllowedIPs: &[]string{}}, http.StatusOK)
		assert.Empty(t, out.AllowedIPs)
		assert.NotEqual(t, http.StatusUnauthorized, MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/org3/repo3").AddTokenAuth(agent.Token), NoExpectedStatus).Code)
	})

	t.Run("web", func(t *testing.T) {
		session := loginUser(t, "user2")
		link := "/org/org3/settings/keys"
		n := name()
		session.MakeRequest(t, NewRequestWithValues(t, "POST", link+"/tokens/new", map[string]string{
			"token_name": n, "token_permission": "read", "token_scopes": "read:repository", "scope": "all",
			"token_agent": "on", "token_expires_at": time.Now().AddDate(0, 0, 10).Format("2006-01-02"), "token_allowed_ips": "10.0.0.0/8\n192.0.2.1",
		}), http.StatusSeeOther)
		tok := unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{Name: n, OwnerType: auth_model.AccessTokenOwnerOrg, OwnerID: 3})
		assert.True(t, tok.IsAgent)
		assert.Equal(t, "10.0.0.0/8,192.0.2.1/32", tok.AllowedIPs)

		page := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK).Body)
		assert.Contains(t, page.Find("#access-token-list").Text(), "Agent")
		assert.Equal(t, 1, page.Find(`#access-token-agent`).Length())

		// an agent without an expiry is refused
		page = NewHTMLParser(t, session.MakeRequest(t, NewRequestWithValues(t, "POST", link+"/tokens/new", map[string]string{
			"token_name": name(), "token_permission": "read", "token_scopes": "read:repository", "scope": "all", "token_agent": "on",
		}), http.StatusOK).Body)
		assert.Equal(t, 1, page.Find("#access-token-error").Length())

		session.MakeRequest(t, NewRequestWithValues(t, "POST", link+"/tokens/disable", map[string]string{"id": fmt.Sprint(tok.ID)}), http.StatusSeeOther)
		assert.True(t, unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: tok.ID}).IsDisabled())
		page = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK).Body)
		assert.Equal(t, 1, page.Find(".access-token-enable").Length())
		assert.Zero(t, page.Find(fmt.Sprintf(`form[action$="/tokens/disable"]:has(input[value="%d"])`, tok.ID)).Length())
		// the disable route only disables
		session.MakeRequest(t, NewRequestWithValues(t, "POST", link+"/tokens/disable", map[string]string{"id": fmt.Sprint(tok.ID), "enable": "true"}), http.StatusSeeOther)
		assert.True(t, unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: tok.ID}).IsDisabled())
		session.MakeRequest(t, NewRequestWithValues(t, "POST", link+"/tokens/enable", map[string]string{"id": fmt.Sprint(tok.ID)}), http.StatusSeeOther)
		assert.False(t, unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: tok.ID}).IsDisabled())

		// a member who isn't an owner can't reach it
		loginUser(t, "user4").MakeRequest(t, NewRequestWithValues(t, "POST", link+"/tokens/disable", map[string]string{"id": fmt.Sprint(tok.ID)}), http.StatusNotFound)
		assert.False(t, unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: tok.ID}).IsDisabled())
	})

	t.Run("package JWTs", func(t *testing.T) {
		pkgOwner := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeReadPackage)
		resp := MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/tokens", api.CreateOwnedAccessTokenOption{
			Name: name(), Scopes: []string{"read:package"}, Permission: "read", Agent: true, ExpiresAt: in(30), AllowedIPs: []string{"203.0.113.0/24"},
		}).AddTokenAuth(pkgOwner), http.StatusCreated)
		var agent api.AccessToken
		DecodeJSON(t, resp, &agent)
		var registry struct {
			Token string `json:"token"`
		}
		mint := NewRequest(t, "GET", "/v2/token")
		mint.SetBasicAuth("agent", agent.Token) // as docker login sends it
		DecodeJSON(t, MakeRequest(t, from("203.0.113.9", mint), http.StatusOK), &registry)
		v2 := func(ip string) int {
			return MakeRequest(t, from(ip, NewRequest(t, "GET", "/v2/").AddTokenAuth(registry.Token)), NoExpectedStatus).Code
		}
		assert.Equal(t, http.StatusOK, v2("203.0.113.9"))
		// a JWT minted from an allowed address is no good elsewhere
		audit_model.ResetActivity()
		since := auditMaxID(t)
		assert.Equal(t, http.StatusUnauthorized, v2("198.51.100.1"))
		tokenRefused(t, since, agent.ID, "ip_not_allowed")
		// nor once its token is disabled
		MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("/api/v1/orgs/org3/tokens/%d/disable", agent.ID)).AddTokenAuth(owner), http.StatusNoContent)
		since = auditMaxID(t)
		assert.Equal(t, http.StatusUnauthorized, v2("203.0.113.9"))
		tokenRefused(t, since, agent.ID, "token_disabled")
	})

	// disabling, like revoking, stays possible where nothing else may change: read-only maintenance, an archived org
	t.Run("disable stays open", func(t *testing.T) {
		orgTok := create(t, "/api/v1/orgs/org3/tokens", api.CreateOwnedAccessTokenOption{
			Name: name(), Scopes: []string{"read:repository"}, Permission: "read", Agent: true, ExpiresAt: in(30),
		}, http.StatusCreated)
		repoTok := create(t, "/api/v1/repos/org3/repo3/tokens", api.CreateOwnedAccessTokenOption{
			Name: name(), Scopes: []string{"read:repository"}, Permission: "read", ExpiresAt: in(30),
		}, http.StatusCreated)
		webTok := create(t, "/api/v1/orgs/org3/tokens", api.CreateOwnedAccessTokenOption{
			Name: name(), Scopes: []string{"read:repository"}, Permission: "read", ExpiresAt: in(30),
		}, http.StatusCreated)
		// a repository in a project, for the project mount of the repository routes
		sys := audit_model.WithSystem(db.DefaultContext, "test")
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		group, err := repo_model.CreateRepoGroup(sys, org3, "tokproj", "")
		require.NoError(t, err)
		_, err = repo_service.CreateRepositoryDirectly(sys, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2}), org3, repo_service.CreateRepoOptions{Name: "tokrepo", GroupID: group.ID})
		require.NoError(t, err)
		projTok := create(t, "/api/v1/repos/org3/tokproj/tokrepo/-/tokens", api.CreateOwnedAccessTokenOption{
			Name: name(), Scopes: []string{"read:repository"}, Permission: "read", ExpiresAt: in(30),
		}, http.StatusCreated)
		repo3 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{OwnerID: 3, LowerName: "repo3"})
		// every repository mount of the token routes
		mounts := []struct {
			tok  *api.AccessToken
			path string
		}{
			{repoTok, fmt.Sprintf("/api/v1/repos/org3/repo3/tokens/%d", repoTok.ID)},
			{repoTok, fmt.Sprintf("/api/v1/repositories/%d/tokens/%d", repo3.ID, repoTok.ID)},
			{projTok, fmt.Sprintf("/api/v1/repos/org3/tokproj/tokrepo/-/tokens/%d", projTok.ID)},
		}
		disabled := func(id int64) bool {
			return unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: id}).IsDisabled()
		}
		set := func(t *testing.T, tok *api.AccessToken, path string, v bool) {
			t.Helper()
			row := unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: tok.ID})
			opts := auth_model.FindOwnedAccessTokensOptions{OwnerType: row.OwnerType, OwnerID: row.OwnerID}
			require.NoError(t, auth_model.SetOwnedAccessTokenDisabled(audit_model.WithSystem(db.DefaultContext, "test"), opts, tok.ID, v, 2, nil), path)
		}
		session := loginUser(t, "user2")
		check := func(t *testing.T) {
			set(t, orgTok, "org", false)
			set(t, repoTok, "repo", false)
			set(t, webTok, "web", true)
			set(t, projTok, "project repo", true)

			// enabling and changing the allow-list stay refused
			resp := MakeRequest(t, NewRequestWithJSON(t, "PATCH", fmt.Sprintf("/api/v1/orgs/org3/tokens/%d", orgTok.ID), api.EditOwnedAccessTokenOption{AllowedIPs: &[]string{"10.0.0.0/8"}}).AddTokenAuth(owner), NoExpectedStatus)
			assert.NotEqual(t, http.StatusOK, resp.Code)
			assert.Empty(t, unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: orgTok.ID}).AllowedIPs)
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/keys/tokens/enable", map[string]string{"id": fmt.Sprint(webTok.ID)}), NoExpectedStatus)
			assert.True(t, disabled(webTok.ID), "enabling is refused")

			// the page shows the disable button, never the enable button
			page := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/keys"), http.StatusOK).Body)
			assert.Positive(t, page.Find(".access-token-disable").Length())
			assert.Zero(t, page.Find(".access-token-enable").Length())

			MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("/api/v1/orgs/org3/tokens/%d/disable", orgTok.ID)).AddTokenAuth(owner), http.StatusNoContent)
			MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("/api/v1/repos/org3/repo3/tokens/%d/disable", repoTok.ID)).AddTokenAuth(owner), http.StatusNoContent)
			assert.True(t, disabled(orgTok.ID))
			assert.True(t, disabled(repoTok.ID))
			// on every repository mount, a PATCH can't enable a disabled token or change its allow-list; disabling works
			no := false
			for _, m := range mounts {
				resp := MakeRequest(t, NewRequestWithJSON(t, "PATCH", m.path, api.EditOwnedAccessTokenOption{Disabled: &no, AllowedIPs: &[]string{"10.0.0.0/8"}}).AddTokenAuth(owner), NoExpectedStatus)
				assert.NotEqual(t, http.StatusOK, resp.Code, m.path)
				row := unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: m.tok.ID})
				assert.True(t, row.IsDisabled(), m.path)
				assert.Empty(t, row.AllowedIPs, m.path)
				MakeRequest(t, NewRequest(t, "POST", m.path+"/disable").AddTokenAuth(owner), http.StatusNoContent)
			}
			set(t, webTok, "web", false)
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/keys/tokens/disable", map[string]string{"id": fmt.Sprint(webTok.ID)}), http.StatusSeeOther)
			assert.True(t, disabled(webTok.ID))
		}
		t.Run("maintenance", func(t *testing.T) {
			defer setMaintenance(t, setting.MaintenanceReadOnly, time.Time{})()
			check(t)
		})
		t.Run("archived organization", func(t *testing.T) {
			archiveOrg3(t, false)
			defer MakeRequest(t, NewRequest(t, "POST", "/api/v1/orgs/org3/unarchive").AddTokenAuth(orgArchiveToken(t, "user2")), http.StatusNoContent)
			check(t)
		})
	})
}

// tokenRefused checks that a refused use of the token id after the entry since was recorded under the token's name
// with reason, and not as an anonymous bad credential.
func tokenRefused(t *testing.T, since, id int64, reason string) {
	t.Helper()
	var entries []*audit_model.Entry
	require.NoError(t, db.GetEngine(t.Context()).Where("id > ? AND action IN (?, ?)", since, "auth.refused", "auth.signin.failed").Find(&entries))
	require.Len(t, entries, 1)
	assert.Equal(t, "auth.refused", entries[0].Action)
	assert.Equal(t, audit_model.CredentialAccessToken, entries[0].TargetType)
	assert.Equal(t, id, entries[0].TargetID)
	assert.NotEmpty(t, entries[0].TargetName)
	assert.Equal(t, reason, auditData(t, entries[0])["reason"])
}
