// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	auth_service "forgejo.org/services/auth"
	"forgejo.org/services/auth/clientmetadata"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pkceS256 returns a code verifier and its S256 challenge.
func pkceS256(seed string) (verifier, challenge string) {
	verifier = "verifier-" + seed + strings.Repeat("v", 43)
	h := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(h[:])
}

func authorizeQuery(clientID, redirect, scope, resource, method, challenge string) string {
	q := url.Values{
		"client_id": {clientID}, "redirect_uri": {redirect}, "response_type": {"code"}, "state": {"st"},
		"code_challenge_method": {method}, "code_challenge": {challenge},
	}
	if scope != "" {
		q.Set("scope", scope)
	}
	if resource != "" {
		q.Set("resource", resource)
	}
	return "/login/oauth/authorize?" + q.Encode()
}

// mcpOAuthToken runs the authorization code flow with PKCE S256 for the MCP resource as the session's user and
// returns the access and refresh tokens.
func mcpOAuthToken(t *testing.T, session *TestSession, clientID, redirect, scope string) (access, refresh string) {
	t.Helper()
	verifier, challenge := pkceS256(clientID)
	resp := session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(clientID, redirect, scope, auth_service.MCPResource(), "S256", challenge)), http.StatusOK)
	page := NewHTMLParser(t, resp.Body)
	resp = session.MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/grant", map[string]string{
		"client_id": clientID, "redirect_uri": redirect, "state": "st", "granted": "true",
		"scope": page.GetInputValueByName("scope"),
	}), http.StatusSeeOther)
	u, err := url.Parse(test.RedirectURL(resp))
	require.NoError(t, err)
	assert.Equal(t, strings.TrimSuffix(setting.AppURL, "/"), u.Query().Get("iss"), "RFC 9207")
	resp = MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/access_token", map[string]string{
		"grant_type": "authorization_code", "client_id": clientID, "code": u.Query().Get("code"),
		"code_verifier": verifier, "redirect_uri": redirect, "resource": auth_service.MCPResource(),
	}), http.StatusOK)
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	DecodeJSON(t, resp, &tok)
	require.NotEmpty(t, tok.AccessToken)
	return tok.AccessToken, tok.RefreshToken
}

// mcpStatus sends tools/list with auth and returns the response.
func mcpStatus(t *testing.T, auth string, status int) *httptest.ResponseRecorder {
	t.Helper()
	req := NewRequestWithBody(t, "POST", "/api/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	return MakeRequest(t, req, status)
}

// clientDocServer serves client metadata documents over TLS on loopback and lets the fetch reach it.
type clientDocServer struct {
	*httptest.Server
	docs    map[string]func(w http.ResponseWriter, r *http.Request)
	fetches atomic.Int64
	n       int
}

func newClientDocServer(t *testing.T) *clientDocServer {
	s := &clientDocServer{docs: map[string]func(http.ResponseWriter, *http.Request){}}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.fetches.Add(1)
		if h := s.docs[r.URL.Path]; h != nil {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(s.Close)
	pool := x509.NewCertPool()
	pool.AddCert(s.Certificate())
	t.Cleanup(test.MockVariableValue(&clientmetadata.TLSClientConfig, &tls.Config{RootCAs: pool}))
	t.Cleanup(test.MockVariableValue(&clientmetadata.AllowedHosts, "loopback"))
	t.Cleanup(test.MockVariableValue(&clientmetadata.UserFetches, &clientmetadata.FetchLimits{}))
	return s
}

// add serves a document built by doc from its own client ID, at a path no earlier test used (the stored
// application is the cache), and returns the client ID.
func (s *clientDocServer) add(t *testing.T, doc func(id string) string) string {
	// tests fetch more documents for one user than the per-user limit allows
	clientmetadata.UserFetches = &clientmetadata.FetchLimits{} // restored by newClientDocServer
	s.n++
	path := fmt.Sprintf("/%s/client-%d.json", strings.ReplaceAll(t.Name(), "/", "_"), s.n)
	id := s.URL + path
	body := doc(id)
	s.docs[path] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}
	return id
}

func TestMCPOAuth(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	auditFresh(t)
	const nativeApp = "ce5a1322-42a7-11ed-b878-0242ac120002" // user2's public fixture app, redirect URI "b"
	issuer := strings.TrimSuffix(setting.AppURL, "/")
	resource := auth_service.MCPResource()
	defer test.MockVariableValue(&setting.OAuth2.EnableClientIDMetadataDocuments, true)()

	t.Run("metadata", func(t *testing.T) {
		resp := mcpStatus(t, "", http.StatusUnauthorized)
		challenge := resp.Header().Get("WWW-Authenticate")
		assert.Contains(t, challenge, `Bearer `)
		assert.Contains(t, challenge, `resource_metadata="`+setting.AppURL+`.well-known/oauth-protected-resource/api/mcp"`)
		assert.Contains(t, challenge, `scope="read:repository read:issue read:organization"`)

		// a refused credential gets the challenge too
		resp = mcpStatus(t, "Bearer not-a-token", http.StatusUnauthorized)
		assert.Contains(t, resp.Header().Get("WWW-Authenticate"), "resource_metadata=")

		var prm map[string]any
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", "/.well-known/oauth-protected-resource/api/mcp"), http.StatusOK), &prm)
		assert.Equal(t, resource, prm["resource"])
		assert.Equal(t, []any{issuer}, prm["authorization_servers"])
		assert.Equal(t, []any{"header"}, prm["bearer_methods_supported"])
		assert.Equal(t, []any{"read:repository", "read:issue", "read:organization"}, prm["scopes_supported"])
		// the root document would have to name the origin as its resource (RFC 9728): there is none
		MakeRequest(t, NewRequest(t, "GET", "/.well-known/oauth-protected-resource"), http.StatusNotFound)

		var as map[string]any
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", "/.well-known/oauth-authorization-server"), http.StatusOK), &as)
		assert.Equal(t, issuer, as["issuer"])
		assert.Equal(t, setting.AppURL+"login/oauth/authorize", as["authorization_endpoint"])
		assert.Equal(t, setting.AppURL+"login/oauth/access_token", as["token_endpoint"])
		assert.Equal(t, []any{"S256"}, as["code_challenge_methods_supported"])
		assert.Equal(t, true, as["client_id_metadata_document_supported"])
		assert.Contains(t, as["token_endpoint_auth_methods_supported"], "none")
		assert.NotContains(t, as, "registration_endpoint", "no Dynamic Client Registration")

		var oidc map[string]any
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", "/.well-known/openid-configuration"), http.StatusOK), &oidc)
		assert.Equal(t, true, oidc["client_id_metadata_document_supported"])
		assert.NotContains(t, oidc, "registration_endpoint")

		defer test.MockVariableValue(&setting.OAuth2.EnableClientIDMetadataDocuments, false)()
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", "/.well-known/oauth-authorization-server"), http.StatusOK), &as)
		assert.Equal(t, false, as["client_id_metadata_document_supported"])
	})

	t.Run("pre-registered client", func(t *testing.T) {
		since := auditMaxID(t)
		session := loginUser(t, "user2")
		access, refresh := mcpOAuthToken(t, session, nativeApp, "b", "read:repository")

		out, errText := mcpCall(t, mcpSession(t, "Bearer "+access), "git_repo_get", map[string]any{"repo": "user2/repo2"})
		require.Empty(t, errText)
		assert.Equal(t, "user2/repo2", out["full_name"])

		// every tool call is audited with the grant it used
		grants, err := auth_model.GetOAuth2GrantsByUserID(db.DefaultContext, 2)
		require.NoError(t, err)
		var grantID int64
		for _, g := range grants {
			if g.Application != nil && g.Application.ClientID == nativeApp {
				grantID = g.ID
			}
		}
		require.NotZero(t, grantID)
		e := auditActivity(t, since, "activity.mcp.tool")
		assert.Equal(t, audit_model.CredentialOAuth2Grant, e.CredentialType)
		assert.Equal(t, grantID, e.CredentialID)
		assert.EqualValues(t, 2, e.ActorID)

		// the token is for the MCP resource only: the API refuses it
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/user").AddTokenAuth(access), http.StatusUnauthorized)
		// and MCP takes it only in the Authorization header
		req := NewRequestWithBody(t, "POST", "/api/mcp?access_token="+access, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		MakeRequest(t, req, http.StatusUnauthorized)

		// the refreshed token keeps the resource
		resp := MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/access_token", map[string]string{
			"grant_type": "refresh_token", "client_id": nativeApp, "refresh_token": refresh,
		}), http.StatusOK)
		var tok map[string]any
		DecodeJSON(t, resp, &tok)
		refreshed := tok["access_token"].(string)
		mcpStatus(t, "Bearer "+refreshed, http.StatusOK)
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/user").AddTokenAuth(refreshed), http.StatusUnauthorized)

		// a refresh can't move the token to another resource
		resp = MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/access_token", map[string]string{
			"grant_type": "refresh_token", "client_id": nativeApp, "refresh_token": tok["refresh_token"].(string),
			"resource": setting.AppURL + "api/v1",
		}), http.StatusBadRequest)
		assert.Contains(t, resp.Body.String(), "invalid_target")
	})

	t.Run("a scope without API scopes gets the MCP scopes", func(t *testing.T) {
		session := loginUser(t, "user4")
		access, _ := mcpOAuthToken(t, session, nativeApp, "b", "openid")
		tools := mcpTools(t, mcpSession(t, "Bearer "+access))
		assert.Contains(t, tools, "git_repo_get")
		assert.NotContains(t, tools, "pr_review", "no write tools")

		// and a stored MCP grant without API scopes never falls back to every scope
		_, err := db.GetEngine(t.Context()).Exec("UPDATE oauth2_grant SET scope = 'openid offline_access' WHERE user_id = 4 AND resource = ?", resource)
		require.NoError(t, err)
		tools = mcpTools(t, mcpSession(t, "Bearer "+access))
		assert.Contains(t, tools, "git_repo_get")
		assert.NotContains(t, tools, "pr_review", "no write tools")
	})

	t.Run("a scope of invalid API scopes only gets nothing", func(t *testing.T) {
		session := loginUser(t, "user10")
		access, _ := mcpOAuthToken(t, session, nativeApp, "b", "openid code:admin")
		grants, err := auth_model.GetOAuth2GrantsByUserID(db.DefaultContext, 10)
		require.NoError(t, err)
		require.Len(t, grants, 1)
		assert.Equal(t, "openid code:admin", grants[0].Scope)
		tools := mcpTools(t, mcpSession(t, "Bearer "+access))
		assert.NotContains(t, tools, "git_repo_get")
		assert.NotContains(t, tools, "pr_review")
	})

	t.Run("API and MCP grants of one application", func(t *testing.T) {
		session := loginUser(t, "user8")
		verifier, challenge := pkceS256("api8")
		session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(nativeApp, "b", "", "", "S256", challenge)), http.StatusOK)
		resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/grant", map[string]string{
			"client_id": nativeApp, "redirect_uri": "b", "state": "st", "granted": "true",
		}), http.StatusSeeOther)
		u, err := url.Parse(test.RedirectURL(resp))
		require.NoError(t, err)
		resp = MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/access_token", map[string]string{
			"grant_type": "authorization_code", "client_id": nativeApp, "code": u.Query().Get("code"),
			"code_verifier": verifier, "redirect_uri": "b",
		}), http.StatusOK)
		var apiTok struct {
			AccessToken  string `json:"access_token"`
			RefreshToken string `json:"refresh_token"`
		}
		DecodeJSON(t, resp, &apiTok)

		// the MCP flow of the same application gets a grant of its own
		mcpAccess, mcpRefresh := mcpOAuthToken(t, session, nativeApp, "b", "read:repository")
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/user").AddTokenAuth(apiTok.AccessToken), http.StatusOK)
		mcpStatus(t, "Bearer "+mcpAccess, http.StatusOK)
		mcpStatus(t, "Bearer "+apiTok.AccessToken, http.StatusUnauthorized)
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/user").AddTokenAuth(mcpAccess), http.StatusUnauthorized)

		// and refreshing one leaves the other working
		refresh := func(token string) string {
			resp := MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/access_token", map[string]string{
				"grant_type": "refresh_token", "client_id": nativeApp, "refresh_token": token,
			}), http.StatusOK)
			var tok map[string]any
			DecodeJSON(t, resp, &tok)
			return tok["access_token"].(string)
		}
		mcpStatus(t, "Bearer "+refresh(mcpRefresh), http.StatusOK)
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/user").AddTokenAuth(refresh(apiTok.RefreshToken)), http.StatusOK)

		// introspection names the resource the token is for
		introspect := func(token string) map[string]any {
			req := NewRequestWithValues(t, "POST", "/login/oauth/introspect", map[string]string{"token": token})
			req.SetBasicAuth("da7da3ba-9a13-4167-856f-3899de0b0138", "4MK8Na6R55smdCY0WuCCumZ6hjRPnGY5saWVRHHjJiA=")
			var out map[string]any
			DecodeJSON(t, MakeRequest(t, req, http.StatusOK), &out)
			return out
		}
		got := introspect(mcpAccess)
		assert.Equal(t, true, got["active"])
		assert.Equal(t, []any{resource}, got["aud"])
		assert.Equal(t, nativeApp, got["client_id"])
		assert.Equal(t, []any{nativeApp}, introspect(apiTok.AccessToken)["aud"])
	})

	t.Run("a token for the API is refused by MCP", func(t *testing.T) {
		token := createOAuth2Token(t, loginUser(t, "user4"), nil)
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/user").AddTokenAuth(token), http.StatusOK)
		resp := mcpStatus(t, "Bearer "+token, http.StatusUnauthorized)
		assert.Contains(t, resp.Header().Get("WWW-Authenticate"), "resource_metadata=")
	})

	t.Run("authorization refusals", func(t *testing.T) {
		session := loginUser(t, "user5")
		_, challenge := pkceS256("x")
		redirected := func(t *testing.T, query, code string) {
			t.Helper()
			resp := session.MakeRequest(t, NewRequest(t, "GET", query), http.StatusSeeOther)
			u, err := url.Parse(test.RedirectURL(resp))
			require.NoError(t, err)
			assert.Equal(t, code, u.Query().Get("error"), query)
			assert.Equal(t, issuer, u.Query().Get("iss"))
		}
		redirected(t, authorizeQuery(nativeApp, "b", "", resource, "plain", "plain-challenge-"+strings.Repeat("p", 43)), "invalid_request")
		redirected(t, authorizeQuery(nativeApp, "b", "", resource, "", ""), "invalid_request")
		redirected(t, authorizeQuery(nativeApp, "b", "", setting.AppURL+"api/v1", "S256", challenge), "invalid_target")
		redirected(t, authorizeQuery(nativeApp, "b", "", "https://elsewhere.example/api/mcp", "S256", challenge), "invalid_target")

		// a code for the API can't be exchanged for an MCP token
		verifier, challenge := pkceS256("api")
		session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(nativeApp, "b", "", "", "S256", challenge)), http.StatusOK)
		resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/grant", map[string]string{
			"client_id": nativeApp, "redirect_uri": "b", "state": "st", "granted": "true",
		}), http.StatusSeeOther)
		u, err := url.Parse(test.RedirectURL(resp))
		require.NoError(t, err)
		resp = MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/access_token", map[string]string{
			"grant_type": "authorization_code", "client_id": nativeApp, "code": u.Query().Get("code"),
			"code_verifier": verifier, "redirect_uri": "b", "resource": resource,
		}), http.StatusBadRequest)
		assert.Contains(t, resp.Body.String(), "invalid_target")
	})

	t.Run("client ID metadata document", func(t *testing.T) {
		srv := newClientDocServer(t)
		session := loginUser(t, "user2")
		id := srv.add(t, func(id string) string {
			return `{"client_id":"` + id + `","client_name":"Editor <b>X</b>","redirect_uris":["http://127.0.0.1:43210/callback"],"token_endpoint_auth_method":"none"}`
		})
		redirect := "http://127.0.0.1:43210/callback"

		_, challenge := pkceS256(id)
		resp := session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(id, redirect, "", "", "S256", challenge)), http.StatusOK)
		body := resp.Body.String()
		page := NewHTMLParser(t, resp.Body)
		assert.Contains(t, body, "Editor &lt;b&gt;X&lt;/b&gt;", "the name is escaped")
		assert.Contains(t, body, "it describes itself at "+id)
		assert.Contains(t, page.Find(".page-content").Text(), "127.0.0.1:")
		assert.Zero(t, page.Find(".oauth2-admin-mark").Length(), "no one here registered it")
		assert.Equal(t, "read:repository read:issue read:organization", page.GetInputValueByName("scope"), "the MCP scopes are the default")

		fetches := srv.fetches.Load()
		access, _ := mcpOAuthToken(t, session, id, redirect, "")
		assert.Equal(t, fetches, srv.fetches.Load(), "the document is cached")
		tools := mcpTools(t, mcpSession(t, "Bearer "+access))
		assert.Contains(t, tools, "git_repo_get")
		assert.NotContains(t, tools, "git_branch_create", "read scopes only")
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/user").AddTokenAuth(access), http.StatusUnauthorized)

		// a tool never returns more than the user reads through the API: user2 can't read user30's private repo
		denied := getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository)
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user30/empty").AddTokenAuth(denied), http.StatusNotFound)
		out, errText := mcpCall(t, mcpSession(t, "Bearer "+access), "git_repo_get", map[string]any{"repo": "user30/empty"})
		assert.Nil(t, out)
		assert.Contains(t, errText, "404")

		// the client is no one's registered application
		app, err := auth_model.GetOAuth2ApplicationByClientID(db.DefaultContext, id)
		require.NoError(t, err)
		assert.False(t, app.ConfidentialClient)
		assert.Zero(t, app.UID)
		admin := loginUser(t, "user1")
		assert.NotContains(t, admin.MakeRequest(t, NewRequest(t, "GET", "/admin/applications"), http.StatusOK).Body.String(), id)
		admin.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/admin/applications/oauth2/%d", app.ID)), http.StatusNotFound)

		// such a client has no secret to send
		verifier, challenge := pkceS256(id + "2")
		session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(id, redirect, "", resource, "S256", challenge)), http.StatusOK)
		resp = session.MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/grant", map[string]string{
			"client_id": id, "redirect_uri": redirect, "state": "st", "granted": "true", "scope": "read:repository read:issue read:organization",
		}), http.StatusSeeOther)
		u, err := url.Parse(test.RedirectURL(resp))
		require.NoError(t, err)
		resp = MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/access_token", map[string]string{
			"grant_type": "authorization_code", "client_id": id, "client_secret": "x", "code": u.Query().Get("code"),
			"code_verifier": verifier, "redirect_uri": redirect,
		}), http.StatusBadRequest)
		assert.Contains(t, resp.Body.String(), "invalid_client")

		// only S256
		resp = session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(id, redirect, "", "", "plain", strings.Repeat("p", 43))), http.StatusSeeOther)
		assert.Contains(t, test.RedirectURL(resp), "error=invalid_request")

		// a redirect URI the document doesn't list is refused without a redirect
		session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(id, "http://127.0.0.1:43210/other", "", "", "S256", challenge)), http.StatusBadRequest)

		t.Run("disabled", func(t *testing.T) {
			defer test.MockVariableValue(&setting.OAuth2.EnableClientIDMetadataDocuments, false)()
			resp := session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(id, redirect, "", "", "S256", challenge)), http.StatusBadRequest)
			assert.Contains(t, resp.Body.String(), "Client ID not registered")
		})
	})

	t.Run("metadata document fetch limits", func(t *testing.T) {
		srv := newClientDocServer(t)
		session := loginUser(t, "user5")
		redirect := "https://client.example/cb"
		_, challenge := pkceS256("limit")
		ids := make([]string, 11)
		for i := range ids {
			ids[i] = srv.add(t, func(id string) string { return `{"client_id":"` + id + `","redirect_uris":["` + redirect + `"]}` })
		}
		clientmetadata.UserFetches = &clientmetadata.FetchLimits{} // restored by newClientDocServer
		for _, id := range ids[:10] {
			session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(id, redirect, "", "", "S256", challenge)), http.StatusOK)
		}
		fetches := srv.fetches.Load()
		resp := session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(ids[10], redirect, "", "", "S256", challenge)), http.StatusBadRequest)
		assert.Contains(t, resp.Body.String(), "too many client metadata documents")
		assert.Equal(t, fetches, srv.fetches.Load(), "not fetched")
		// a stored document is no fetch, and another user has a limit of their own
		session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(ids[0], redirect, "", "", "S256", challenge)), http.StatusOK)
		loginUser(t, "user2").MakeRequest(t, NewRequest(t, "GET", authorizeQuery(ids[10], redirect, "", "", "S256", challenge)), http.StatusOK)

		t.Run("host allow-list", func(t *testing.T) {
			defer test.MockVariableValue(&setting.OAuth2.ClientIDMetadataDocumentHosts, "client.example")()
			id := srv.add(t, func(id string) string { return `{"client_id":"` + id + `","redirect_uris":["` + redirect + `"]}` })
			fetches := srv.fetches.Load()
			resp := session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(id, redirect, "", "", "S256", challenge)), http.StatusBadRequest)
			assert.Contains(t, resp.Body.String(), "not allowed here")
			assert.Equal(t, fetches, srv.fetches.Load(), "not fetched")
		})

		t.Run("unused clients are removed", func(t *testing.T) {
			_, err := db.GetEngine(t.Context()).Exec("UPDATE oauth2_application SET updated_unix = 1 WHERE client_id LIKE ?", srv.URL+"/%")
			require.NoError(t, err)
			used := srv.add(t, func(id string) string {
				return `{"client_id":"` + id + `","redirect_uris":["http://127.0.0.1:43210/callback"]}`
			})
			mcpOAuthToken(t, session, used, "http://127.0.0.1:43210/callback", "")
			_, err = db.GetEngine(t.Context()).Exec("UPDATE oauth2_application SET updated_unix = 1 WHERE client_id = ?", used)
			require.NoError(t, err)
			fresh := srv.add(t, func(id string) string { return `{"client_id":"` + id + `","redirect_uris":["` + redirect + `"]}` })
			session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(fresh, redirect, "", "", "S256", challenge)), http.StatusOK)

			since := auditMaxID(t)
			removed, err := clientmetadata.DeleteUnused(audit_model.WithSystem(t.Context(), "cron"), time.Hour)
			require.NoError(t, err)
			assert.EqualValues(t, len(ids), removed, "the old documents without grants")
			deleted := auditActions(t, since, "credential.oauth2_app.deleted")
			assert.Len(t, deleted, len(ids), "each one is recorded")
			for _, e := range deleted {
				assert.Equal(t, audit_model.ActorSystem, e.ActorType)
			}
			for _, id := range ids {
				_, err := auth_model.GetOAuth2ApplicationByClientID(db.DefaultContext, id)
				assert.True(t, auth_model.IsErrOauthClientIDInvalid(err), id)
			}
			for _, id := range []string{used, fresh} {
				_, err := auth_model.GetOAuth2ApplicationByClientID(db.DefaultContext, id)
				require.NoError(t, err, id)
			}
			// a registered application is never removed
			_, err = auth_model.GetOAuth2ApplicationByClientID(db.DefaultContext, nativeApp)
			require.NoError(t, err)
		})
	})

	t.Run("bad metadata documents", func(t *testing.T) {
		srv := newClientDocServer(t)
		session := loginUser(t, "user2")
		_, challenge := pkceS256("bad")
		redirect := "https://client.example/cb"
		good := func(id string) string {
			return `{"client_id":"` + id + `","redirect_uris":["` + redirect + `"]`
		}
		refused := func(t *testing.T, id, reason string) {
			t.Helper()
			resp := session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(id, redirect, "", "", "S256", challenge)), http.StatusBadRequest)
			assert.Contains(t, resp.Body.String(), reason, id)
			assert.Empty(t, resp.Header().Get("Location"), "never redirected to the client")
			_, err := auth_model.GetOAuth2ApplicationByClientID(db.DefaultContext, id)
			assert.True(t, auth_model.IsErrOauthClientIDInvalid(err), "an unusable document is never stored")
			// and never cached: the next request fetches again
			fetches := srv.fetches.Load()
			session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(id, redirect, "", "", "S256", challenge)), http.StatusBadRequest)
			if clientmetadata.AllowedHosts == "loopback" {
				assert.Greater(t, srv.fetches.Load(), fetches, "fetched again")
			}
		}
		for reason, doc := range map[string]func(id string) string{
			"client_id is not the URL":      func(string) string { return good(srv.URL+"/other.json") + `}` },
			"must not hold a client secret": func(id string) string { return good(id) + `,"client_secret":"s"}` },
			"authentication method none":    func(id string) string { return good(id) + `,"token_endpoint_auth_method":"client_secret_basic"}` },
			"redirect URI must use https": func(id string) string {
				return `{"client_id":"` + id + `","redirect_uris":["http://client.example/cb"]}`
			},
			"redirect_uris":            func(id string) string { return `{"client_id":"` + id + `"}` },
			"not a JSON object":        func(string) string { return `["no"]` },
			"larger than":              func(id string) string { return good(id) + `,"x":"` + strings.Repeat("x", 6000) + `"}` },
			"authorization_code grant": func(id string) string { return good(id) + `,"grant_types":["client_credentials"]}` },
			"both jwks and jwks_uri":   func(id string) string { return good(id) + `,"jwks":{},"jwks_uri":"https://client.example/k"}` },
			"code response type":       func(id string) string { return good(id) + `,"response_types":["token"]}` },
			"not one of token_endpoint_auth_m": func(id string) string {
				return good(id) + `,"token_endpoint_auth_method":"none","token_endpoint_auth_methods_supported":["private_key_jwt"]}`
			},
		} {
			t.Run(reason, func(t *testing.T) {
				refused(t, srv.add(t, doc), reason)
			})
		}

		t.Run("redirect", func(t *testing.T) {
			target := srv.add(t, func(id string) string { return good(id) + `}` })
			path := "/" + strings.ReplaceAll(t.Name(), "/", "_") + "/moved.json"
			srv.docs[path] = func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target, http.StatusFound) }
			refused(t, srv.URL+path, "answered 302")
		})
		t.Run("missing", func(t *testing.T) {
			refused(t, srv.URL+"/missing/client.json", "answered 404")
		})
		t.Run("private address", func(t *testing.T) {
			defer test.MockVariableValue(&clientmetadata.AllowedHosts, "external")()
			refused(t, srv.add(t, func(id string) string { return good(id) + `}` }), "could not be fetched")
		})
		t.Run("bad client ID URL", func(t *testing.T) {
			for _, id := range []string{srv.URL + "/", srv.URL + "/c.json?x=1", srv.URL + "/a/../c.json", strings.Replace(srv.URL, "https://", "https://u:p@", 1) + "/c.json"} {
				fetches := srv.fetches.Load()
				session.MakeRequest(t, NewRequest(t, "GET", authorizeQuery(id, redirect, "", "", "S256", challenge)), http.StatusBadRequest)
				assert.Equal(t, fetches, srv.fetches.Load(), "not fetched: %s", id)
			}
		})
	})

	t.Run("tool calls are audited", func(t *testing.T) {
		since := auditMaxID(t)
		access, _ := mcpOAuthToken(t, loginUser(t, "user2"), nativeApp, "b", "read:repository")
		_, errText := mcpCall(t, mcpSession(t, "Bearer "+access), "git_branches_list", map[string]any{"repo": "user2/repo1"})
		require.Empty(t, errText)
		e := auditActivity(t, since, "activity.mcp.tool")
		raw, err := json.Marshal(e.Data)
		require.NoError(t, err)
		assert.Contains(t, string(raw), "git_branches_list")
		assert.Equal(t, audit_model.CredentialOAuth2Grant, e.CredentialType)
	})
}

// TestOAuthAuthorizeWithoutResource replays the e2e "Authorize OAuth2 application" flow: an authorization without a
// resource and without PKCE for a confidential application works as before the MCP resource existed, and the
// redirect carries only code and state.
func TestOAuthAuthorizeWithoutResource(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	redirect := setting.AppURL + "e2e-callback"
	req := NewRequestWithJSON(t, "POST", "/api/v1/user/applications/oauth2", &api.CreateOAuth2ApplicationOptions{
		Name: "plain-authorize", RedirectURIs: []string{redirect}, ConfidentialClient: true,
	}).AddBasicAuth("user1")
	var app api.OAuth2Application
	DecodeJSON(t, MakeRequest(t, req, http.StatusCreated), &app)

	session := loginUser(t, "user1")
	resp := session.MakeRequest(t, NewRequest(t, "GET", "/login/oauth/authorize?client_id="+app.ClientID+
		"&redirect_uri="+url.QueryEscape(redirect)+"&scope=read%3Auser&state=st1&response_type=code"), http.StatusOK)
	page := NewHTMLParser(t, resp.Body)
	assert.Contains(t, page.Find(".page-content").Text(), "read:user")
	resp = session.MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/grant", map[string]string{
		"client_id": app.ClientID, "redirect_uri": redirect, "state": "st1", "granted": "true",
		"scope": page.GetInputValueByName("scope"),
	}), http.StatusSeeOther)
	assert.Regexp(t, "^"+regexp.QuoteMeta(redirect)+`\?code=gta_[0-9a-z]{52}&state=st1$`, test.RedirectURL(resp))
}
