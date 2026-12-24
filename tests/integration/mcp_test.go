// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	unit_model "forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	api_repo "forgejo.org/routers/api/v1/repo"
	"forgejo.org/services/codesearch"
	"forgejo.org/tests"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mcpTransport sends the MCP client's requests to the test routes with an Authorization header.
type mcpTransport struct{ auth string }

func (m mcpTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	if m.auth != "" {
		req.Header.Set("Authorization", m.auth)
	}
	req.RequestURI, req.RemoteAddr = req.URL.RequestURI(), "127.0.0.1:4242"
	w := httptest.NewRecorder()
	testWebRoutes.ServeHTTP(w, req)
	return w.Result(), nil
}

// mcpSession connects the official Go SDK client to /api/mcp with an Authorization header.
func mcpSession(t *testing.T, auth string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "gitdepo-test", Version: "1"}, nil)
	s, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   "http://localhost/api/mcp",
		HTTPClient: &http.Client{Transport: mcpTransport{auth}},
	}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// mcpCall calls a tool and returns its structured result, or the tool error's text.
func mcpCall(t *testing.T, s *mcp.ClientSession, tool string, args map[string]any) (map[string]any, string) {
	t.Helper()
	res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	require.NoError(t, err)
	if res.IsError {
		require.NotEmpty(t, res.Content)
		return nil, res.Content[0].(*mcp.TextContent).Text
	}
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	out := map[string]any{}
	require.NoError(t, json.Unmarshal(raw, &out), string(raw))
	return out, ""
}

func mcpTools(t *testing.T, s *mcp.ClientSession) []string {
	t.Helper()
	res, err := s.ListTools(t.Context(), nil)
	require.NoError(t, err)
	names := []string{}
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestMCP(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	auditFresh(t)

	readAll := []auth_model.AccessTokenScope{auth_model.AccessTokenScopeReadRepository, auth_model.AccessTokenScopeReadIssue, auth_model.AccessTokenScopeReadOrganization}
	user2 := getUserToken(t, "user2", readAll...)
	user4 := getUserToken(t, "user4", readAll...)
	user29 := getUserToken(t, "user29", readAll...) // restricted
	user2Public := getUserToken(t, "user2", append([]auth_model.AccessTokenScope{auth_model.AccessTokenScopePublicOnly}, readAll...)...)

	// every tool call is compared with the same token's API request: a tool succeeds only when the API does, with the
	// same answer
	type probe struct {
		tool string
		args map[string]any
		api  string
	}
	probes := func(repo string) []probe {
		api := "/api/v1/repos/" + repo
		return []probe{
			{"git_repo_get", map[string]any{"repo": repo}, api},
			{"git_branches_list", map[string]any{"repo": repo}, api + "/branches"},
			{"git_tags_list", map[string]any{"repo": repo}, api + "/tags"},
			{"git_commits_list", map[string]any{"repo": repo}, api + "/commits"},
			{"git_commit_get", map[string]any{"repo": repo, "sha": "master"}, api + "/git/commits/master"},
			{"git_tree_list", map[string]any{"repo": repo}, api + "/contents"},
			{"git_file_read", map[string]any{"repo": repo, "path": "README.md"}, api + "/contents/README.md"},
			{"git_compare", map[string]any{"repo": repo, "base": "master", "head": "master"}, api + "/compare/master...master"},
			{"pr_list", map[string]any{"repo": repo, "state": "all"}, api + "/pulls?state=all"},
			{"pr_get", map[string]any{"repo": repo, "number": 2}, api + "/pulls/2"},
			{"pr_diff", map[string]any{"repo": repo, "number": 2}, api + "/pulls/2.diff"},
			{"pr_changes", map[string]any{"repo": repo, "number": 2}, api + "/pulls/2/files"},
			{"pr_commits", map[string]any{"repo": repo, "number": 2}, api + "/pulls/2/commits"},
			{"pr_activities", map[string]any{"repo": repo, "number": 2}, api + "/pulls/2"},
			{"pr_comments_list", map[string]any{"repo": repo, "number": 2}, api + "/pulls/2"},
			{"pr_merge_check", map[string]any{"repo": repo, "number": 2}, api + "/pulls/2/merge-check"},
			{"build_status_list", map[string]any{"repo": repo, "ref": "master"}, api + "/commits/master/status"},
		}
	}
	parity := func(t *testing.T, token string, ps []probe) (ok, refused int) {
		t.Helper()
		s := mcpSession(t, "Bearer "+token)
		for _, p := range ps {
			resp := MakeRequest(t, NewRequest(t, "GET", p.api).AddTokenAuth(token), NoExpectedStatus)
			out, errText := mcpCall(t, s, p.tool, p.args)
			if resp.Code != http.StatusOK {
				assert.Nil(t, out, "%s: the API answered %d", p.tool, resp.Code)
				assert.Contains(t, errText, http.StatusText(resp.Code), p.tool)
				refused++
				continue
			}
			assert.Empty(t, errText, "%s: the API answered 200", p.tool)
			ok++
		}
		return ok, refused
	}

	t.Run("owner reads public and private repositories", func(t *testing.T) {
		ok, refused := parity(t, user2, probes("user2/repo1"))
		assert.Equal(t, 17, ok)
		assert.Zero(t, refused)
		ok, _ = parity(t, user2, probes("user2/repo2")) // repo2 has no pull requests
		assert.Positive(t, ok)
	})
	t.Run("another user can't read a private repository", func(t *testing.T) {
		for _, repo := range []string{"user2/repo2", "privated_org/private_repo_on_private_org"} {
			ok, _ := parity(t, user4, probes(repo))
			assert.Zero(t, ok, repo)
		}
		_, refused := parity(t, user4, probes("user2/repo1"))
		assert.Zero(t, refused)
	})
	t.Run("restricted user", func(t *testing.T) {
		parity(t, user29, probes("user2/repo1"))
		ok, _ := parity(t, user29, probes("user2/repo2"))
		assert.Zero(t, ok)
	})
	t.Run("public-only token", func(t *testing.T) {
		ok, _ := parity(t, user2Public, probes("user2/repo2"))
		assert.Zero(t, ok)
		_, refused := parity(t, user2Public, probes("user2/repo1"))
		assert.Zero(t, refused)
	})
	t.Run("lists", func(t *testing.T) {
		s := mcpSession(t, "Bearer "+user4)
		out, errText := mcpCall(t, s, "git_repos_list", map[string]any{"query": "repo", "limit": 100})
		require.Empty(t, errText)
		names := []string{}
		for _, r := range out["items"].([]any) {
			names = append(names, r.(map[string]any)["full_name"].(string))
		}
		assert.Contains(t, names, "user2/repo1")
		assert.NotContains(t, names, "user2/repo2")
		assert.NotContains(t, names, "privated_org/private_repo_on_private_org")

		out, errText = mcpCall(t, s, "git_branches_list", map[string]any{"repo": "user2/repo1", "limit": 1})
		require.Empty(t, errText)
		assert.Len(t, out["items"], 1)
		assert.EqualValues(t, 2, out["next_page"])

		for _, org := range []string{"org3", "privated_org"} {
			resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/orgs/"+org+"/projects").AddTokenAuth(user4), NoExpectedStatus)
			_, errText = mcpCall(t, s, "git_projects_list", map[string]any{"org": org})
			assert.Equal(t, resp.Code == http.StatusOK, errText == "", org)
		}
	})
	t.Run("file read", func(t *testing.T) {
		s := mcpSession(t, "Bearer "+user2)
		out, errText := mcpCall(t, s, "git_file_read", map[string]any{"repo": "user2/repo1", "path": "README.md"})
		require.Empty(t, errText)
		resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/repo1/raw/README.md").AddTokenAuth(user2), http.StatusOK)
		assert.Equal(t, resp.Body.String(), out["text"])

		_, errText = mcpCall(t, s, "git_file_read", map[string]any{"repo": "user2/repo1", "path": "missing.md"})
		assert.Contains(t, errText, "404")
		_, errText = mcpCall(t, s, "git_file_read", map[string]any{"repo": "user2/../repo1", "path": "README.md"})
		assert.Contains(t, errText, "owner/repo")

		out, errText = mcpCall(t, s, "pr_diff", map[string]any{"repo": "user2/repo1", "number": 2})
		require.Empty(t, errText)
		resp = MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/repo1/pulls/2.diff").AddTokenAuth(user2), http.StatusOK)
		assert.Equal(t, resp.Body.String(), out["diff"])
		assert.Equal(t, false, out["truncated"])
	})
	t.Run("renamed repository", func(t *testing.T) {
		// the API redirects user2/oldrepo1 to user2/repo1; the tool follows it once
		s := mcpSession(t, "Bearer "+user2)
		out, errText := mcpCall(t, s, "git_repo_get", map[string]any{"repo": "user2/oldrepo1"})
		require.Empty(t, errText)
		assert.Equal(t, "user2/repo1", out["full_name"])
		out, errText = mcpCall(t, s, "git_file_read", map[string]any{"repo": "user2/oldrepo1", "path": "README.md"})
		require.Empty(t, errText)
		assert.NotEmpty(t, out["text"])
	})
	t.Run("large files", func(t *testing.T) {
		writer := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)
		for i, f := range []struct {
			name string
			size int
		}{{"exact.txt", 1 << 20}, {"over.txt", 1<<20 + 1}, {"big.txt", 7 << 20}} {
			opts := map[string]any{"message": f.name, "content": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", f.size)))}
			if i == 0 {
				opts["new_branch"] = "mcp-large"
			} else {
				opts["branch"] = "mcp-large"
			}
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/repo1/contents/"+f.name, opts).AddTokenAuth(writer), http.StatusCreated)
		}
		s := mcpSession(t, "Bearer "+user2)
		out, errText := mcpCall(t, s, "git_file_read", map[string]any{"repo": "user2/repo1", "ref": "mcp-large", "path": "exact.txt"})
		require.Empty(t, errText)
		assert.Len(t, out["text"], 1<<20)
		for _, name := range []string{"over.txt", "big.txt"} {
			_, errText = mcpCall(t, s, "git_file_read", map[string]any{"repo": "user2/repo1", "ref": "mcp-large", "path": name})
			assert.Equal(t, "the file is larger than 1 MiB", errText, name)
		}
	})
	t.Run("paths stay in the repository", func(t *testing.T) {
		s := mcpSession(t, "Bearer "+user4)
		for tool, path := range map[string]string{
			"git_file_read": "../../repo2/README.md",
			"git_tree_list": "../../repo2",
		} {
			_, errText := mcpCall(t, s, tool, map[string]any{"repo": "user2/repo1", "path": path})
			assert.Contains(t, errText, "404", tool)
		}
		_, errText := mcpCall(t, s, "git_file_read", map[string]any{"repo": "user2/repo1", "path": "..%2F..%2Frepo2%2FREADME.md"})
		assert.Contains(t, errText, "404")
	})
	t.Run("sudo is refused", func(t *testing.T) {
		admin := getUserToken(t, "user1", readAll...)
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
		for _, sudo := range []struct{ header, query string }{
			{header: "Sudo"}, {header: "X-Gitea-Sudo"}, {header: "X-Forgejo-Sudo"}, {query: "?sudo=user2"},
		} {
			req := NewRequestWithBody(t, "POST", "/api/mcp"+sudo.query, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if sudo.header != "" {
				req.Header.Set(sudo.header, "user2")
			}
			resp := MakeRequest(t, req.AddTokenAuth(admin), http.StatusBadRequest)
			assert.Contains(t, resp.Body.String(), "sudo", sudo)
		}
	})
	t.Run("scopes filter the tools", func(t *testing.T) {
		all := mcpTools(t, mcpSession(t, "Bearer "+user2))
		assert.Subset(t, all, []string{"git_projects_list", "git_repo_get", "pr_activities", "pr_comments_list", "code_search", "build_status_list"})
		// read scopes list only read-only tools
		listed, err := mcpSession(t, "Bearer "+user2).ListTools(t.Context(), nil)
		require.NoError(t, err)
		for _, tool := range listed.Tools {
			assert.True(t, tool.Annotations.ReadOnlyHint, tool.Name)
		}

		s := mcpSession(t, "Bearer "+getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository))
		repoOnly := mcpTools(t, s)
		assert.Contains(t, repoOnly, "git_repo_get")
		assert.NotContains(t, repoOnly, "pr_activities")
		assert.NotContains(t, repoOnly, "git_projects_list")
		// without the organization scope git_repos_list has no organization or project filter
		tools, err := s.ListTools(t.Context(), nil)
		require.NoError(t, err)
		for _, tool := range tools.Tools {
			if tool.Name == "git_repos_list" {
				schema, err := json.Marshal(tool.InputSchema)
				require.NoError(t, err)
				assert.Contains(t, string(schema), `"query"`)
				assert.NotContains(t, string(schema), `"org"`)
				assert.NotContains(t, string(schema), `"project_id"`)
			}
		}
		_, err = s.CallTool(t.Context(), &mcp.CallToolParams{Name: "pr_activities", Arguments: map[string]any{"repo": "user2/repo1", "number": 2}})
		require.Error(t, err)

		none := mcpTools(t, mcpSession(t, "Bearer "+getUserToken(t, "user2", auth_model.AccessTokenScopeReadUser)))
		assert.Empty(t, none)
	})
	t.Run("OAuth2 token", func(t *testing.T) {
		since := auditMaxID(t)
		// a token issued for the MCP resource (an API token is refused: TestMCPOAuth)
		scopes := make([]string, 0, len(readAll))
		for _, s := range readAll {
			scopes = append(scopes, string(s))
		}
		token, _ := mcpOAuthToken(t, loginUser(t, "user2"), "ce5a1322-42a7-11ed-b878-0242ac120002", "b", strings.Join(scopes, " "))
		out, errText := mcpCall(t, mcpSession(t, "Bearer "+token), "git_repo_get", map[string]any{"repo": "user2/repo2"})
		require.Empty(t, errText)
		assert.Equal(t, "user2/repo2", out["full_name"])
		e := auditActivity(t, since, "activity.mcp.tool")
		assert.Equal(t, audit_model.CredentialOAuth2Grant, e.CredentialType)
	})
	t.Run("only token credentials", func(t *testing.T) {
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
		for name, auth := range map[string]string{
			"none":     "",
			"password": "Basic " + base64.StdEncoding.EncodeToString([]byte("user2:password")),
		} {
			req := NewRequestWithBody(t, "POST", "/api/mcp", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if auth != "" {
				req.Header.Set("Authorization", auth)
			}
			resp := MakeRequest(t, req, http.StatusUnauthorized)
			assert.Contains(t, resp.Header().Get("WWW-Authenticate"), "Bearer", name)
		}
	})
	t.Run("plain JSON-RPC client", func(t *testing.T) {
		// a client without the SDK: one stateless POST per call
		req := NewRequestWithBody(t, "POST", "/api/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"git_repo_get","arguments":{"repo":"user2/repo1"}}}`,
		))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
		resp := MakeRequest(t, req.AddTokenAuth(user4), http.StatusOK)
		var rpc struct {
			Result struct {
				IsError           bool           `json:"isError"`
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
		}
		DecodeJSON(t, resp, &rpc)
		assert.False(t, rpc.Result.IsError)
		assert.Equal(t, "user2/repo1", rpc.Result.StructuredContent["full_name"])
		MakeRequest(t, NewRequest(t, "GET", "/api/mcp").AddTokenAuth(user4), http.StatusMethodNotAllowed)
	})
	t.Run("audit", func(t *testing.T) {
		auditFresh(t)
		since := auditMaxID(t)
		s := mcpSession(t, "Bearer "+user2)
		_, errText := mcpCall(t, s, "git_repo_get", map[string]any{"repo": "user2/repo2"})
		require.Empty(t, errText)
		tok, err := auth_model.GetAccessTokenBySHA(t.Context(), user2)
		require.NoError(t, err)
		e := auditActivity(t, since, "activity.mcp.tool")
		assert.Equal(t, audit_model.CredentialAccessToken, e.CredentialType)
		assert.Equal(t, tok.ID, e.CredentialID)
		assert.EqualValues(t, 2, e.ActorID)
		assert.EqualValues(t, 2, e.RepoID)
		assert.Equal(t, "user2/repo2", e.TargetName)
		assert.Equal(t, map[string]any{"tool": "git_repo_get", "status": float64(200), "target": "repo"}, auditData(t, e))

		// a refused call names no repository; repeated ones are aggregated
		since = auditMaxID(t)
		s4 := mcpSession(t, "Bearer "+user4)
		for range 3 {
			_, errText = mcpCall(t, s4, "git_repo_get", map[string]any{"repo": "user2/repo2"})
			assert.Contains(t, errText, "404")
		}
		e = auditActivity(t, since, "activity.mcp.tool")
		assert.Equal(t, audit_model.ResultFailure, e.Result)
		assert.Zero(t, e.RepoID)
		assert.Equal(t, map[string]any{"tool": "git_repo_get", "status": float64(404), "target": "user"}, auditData(t, e))
		audit_model.FlushAggregated(t.Context(), true)
		agg := auditActivity(t, since, "activity.mcp.tool.aggregated")
		assert.EqualValues(t, 2, auditData(t, agg)["count"])
	})
	t.Run("audit of calls the SDK refuses", func(t *testing.T) {
		auditFresh(t)
		since := auditMaxID(t)
		s := mcpSession(t, "Bearer "+user2)
		// an unknown tool, one the read-only token hides and arguments that don't match the schema never reach a tool
		for _, name := range []string{"no_such_tool", "pr_review"} {
			res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
			assert.True(t, err != nil || res.IsError, name)
		}
		res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: "git_repo_get", Arguments: map[string]any{"repo": 5}})
		assert.True(t, err != nil || res.IsError)
		entries := auditActions(t, since, "activity.mcp.tool")
		require.Len(t, entries, 3)
		for i, want := range []map[string]any{
			{"tool": "no_such_tool", "status": float64(404), "target": "user"},
			{"tool": "pr_review", "status": float64(404), "target": "user"},
			{"tool": "git_repo_get", "status": float64(422), "target": "user"},
		} {
			assert.Equal(t, audit_model.ResultFailure, entries[i].Result)
			assert.EqualValues(t, 2, entries[i].ActorID)
			assert.Equal(t, want, auditData(t, entries[i]))
		}
	})
	t.Run("read-only maintenance", func(t *testing.T) {
		defer setMaintenance(t, setting.MaintenanceReadOnly, time.Time{})()
		out, errText := mcpCall(t, mcpSession(t, "Bearer "+user2), "git_repo_get", map[string]any{"repo": "user2/repo1"})
		require.Empty(t, errText)
		assert.Equal(t, "user2/repo1", out["full_name"])
	})
	t.Run("disabled unit", func(t *testing.T) {
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
		_, err := db.GetEngine(t.Context()).Delete(&repo_model.RepoUnit{RepoID: repo.ID, Type: unit_model.TypePullRequests})
		require.NoError(t, err)
		ps := slices.DeleteFunc(probes("user2/repo1"), func(p probe) bool { return !strings.HasPrefix(p.tool, "pr_") })
		ok, _ := parity(t, user2, ps)
		assert.Zero(t, ok)
	})
}

func TestMCPCodeSearch(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
	codesearch.ReadableCache.Purge() // a set an earlier test cached may miss a repository
	t.Cleanup(codesearch.ReadableCache.Purge)

	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	for _, name := range []string{"repo1", "repo2"} { // public, private
		repo, err := repo_model.GetRepositoryByOwnerAndName(db.DefaultContext, "user2", name)
		require.NoError(t, err)
		newBranchFile(t, user, repo, repo.DefaultBranch, repo.DefaultBranch, "needle.go", "func McpNeedle() {}\n-P marker\n")
		code_indexer.UpdateRepoIndexer(repo)
	}
	newBranchFile(t, user, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1}), "master", "mcpdev", "dev.go", "func McpDevOnly() {}")

	files := func(out map[string]any) []string {
		names := []string{}
		for _, it := range out["items"].([]any) {
			r := it.(map[string]any)
			name := r["filename"].(string)
			if repo, ok := r["repository"].(string); ok {
				name = repo + ":" + name
			}
			names = append(names, name)
		}
		return names
	}

	owner := mcpSession(t, "Bearer "+getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository))
	other := mcpSession(t, "Bearer "+getUserToken(t, "user4", auth_model.AccessTokenScopeReadRepository))
	public := mcpSession(t, "Bearer "+getUserToken(t, "user2", auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeReadRepository))

	t.Run("every repository", func(t *testing.T) {
		out, errText := mcpCall(t, owner, "code_search", map[string]any{"query": "McpNeedle"})
		require.Empty(t, errText)
		assert.ElementsMatch(t, []string{"user2/repo1:needle.go", "user2/repo2:needle.go"}, files(out))
		for _, s := range []*mcp.ClientSession{other, public} {
			out, errText = mcpCall(t, s, "code_search", map[string]any{"query": "McpNeedle"})
			require.Empty(t, errText)
			assert.Equal(t, []string{"user2/repo1:needle.go"}, files(out))
		}
		_, errText = mcpCall(t, owner, "code_search", map[string]any{"query": "McpNeedle", "ref": "master"})
		assert.Contains(t, errText, "need repo")
	})

	t.Run("one repository at a ref", func(t *testing.T) {
		out, errText := mcpCall(t, owner, "code_search", map[string]any{"repo": "user2/repo1", "query": "McpDevOnly", "ref": "mcpdev"})
		require.Empty(t, errText)
		assert.Equal(t, []string{"dev.go"}, files(out))
		out, errText = mcpCall(t, owner, "code_search", map[string]any{"repo": "user2/repo1", "query": "-P", "ref": "master", "mode": "regex"})
		require.Empty(t, errText)
		assert.Equal(t, []string{"needle.go"}, files(out))

		_, errText = mcpCall(t, owner, "code_search", map[string]any{"repo": "user2/repo1", "query": "a", "ref": "--open-files-in-pager=x"})
		assert.Contains(t, errText, http.StatusText(http.StatusNotFound))
		// a private repository answers like a missing one
		for _, s := range []*mcp.ClientSession{other, public} {
			_, errText = mcpCall(t, s, "code_search", map[string]any{"repo": "user2/repo2", "query": "McpNeedle", "ref": "master"})
			assert.Contains(t, errText, http.StatusText(http.StatusNotFound))
		}
		out, errText = mcpCall(t, owner, "code_search", map[string]any{"repo": "user2/repo2", "query": "McpNeedle", "ref": "master"})
		require.Empty(t, errText)
		assert.Equal(t, []string{"needle.go"}, files(out))
	})

	t.Run("structured content and pages", func(t *testing.T) {
		res, err := owner.CallTool(t.Context(), &mcp.CallToolParams{Name: "code_search", Arguments: map[string]any{"query": "McpNeedle", "limit": 1}})
		require.NoError(t, err)
		require.False(t, res.IsError)
		raw, err := json.Marshal(res.StructuredContent)
		require.NoError(t, err)
		var first struct {
			Items    []map[string]any `json:"items"`
			NextPage int              `json:"next_page"`
		}
		require.NoError(t, json.Unmarshal(raw, &first), string(raw)) // an object, not a list
		assert.Len(t, first.Items, 1)
		assert.Equal(t, 2, first.NextPage)

		out, errText := mcpCall(t, owner, "code_search", map[string]any{"query": "McpNeedle", "limit": 1, "page": 2})
		require.Empty(t, errText)
		assert.Len(t, out["items"], 1)
		assert.EqualValues(t, 0, out["next_page"], "no empty page after the last result")
		assert.NotContains(t, out, "incomplete")

		defer test.MockVariableValue(&api_repo.GrepMaxFiles, 1)()
		out, errText = mcpCall(t, owner, "code_search", map[string]any{"repo": "user2/repo1", "query": "e", "ref": "master"})
		require.Empty(t, errText)
		assert.Equal(t, true, out["incomplete"])
	})

	t.Run("one repository from the index", func(t *testing.T) {
		out, errText := mcpCall(t, owner, "code_search", map[string]any{"repo": "user2/repo1", "query": "McpNeedle"})
		require.Empty(t, errText)
		assert.Equal(t, []string{"needle.go"}, files(out))
	})
}
