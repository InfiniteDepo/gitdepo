// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mcpToolCase is one call of a tool, with arguments the repository's owner may use.
type mcpToolCase struct {
	tool string
	args map[string]any
}

// mcpToolCases calls every MCP tool on repo (a private repository), its pull request number with head branch head,
// and a task of it; org tools name org. TestMCPToolAuthorization fails when a tool is missing here, so every new tool
// gets its authorization checked.
func mcpToolCases(repo, org, head, sha string, number, taskID int64) []mcpToolCase {
	r := func(args map[string]any) map[string]any {
		args["repo"] = repo
		return args
	}
	return []mcpToolCase{
		{"git_projects_list", map[string]any{"org": org}},
		{"git_repos_list", map[string]any{"org": org}},
		{"git_repo_get", r(map[string]any{})},
		{"git_branches_list", r(map[string]any{})},
		{"git_tags_list", r(map[string]any{})},
		{"git_commits_list", r(map[string]any{})},
		{"git_commit_get", r(map[string]any{"sha": sha})},
		{"git_tree_list", r(map[string]any{})},
		{"git_file_read", r(map[string]any{"ref": head, "path": "mcp-authz.txt"})},
		{"git_compare", r(map[string]any{"base": "master", "head": head})},
		{"code_search", r(map[string]any{"query": "repo"})},
		{"pr_list", r(map[string]any{"state": "all"})},
		{"pr_get", r(map[string]any{"number": number})},
		{"pr_diff", r(map[string]any{"number": number})},
		{"pr_changes", r(map[string]any{"number": number})},
		{"pr_commits", r(map[string]any{"number": number})},
		{"pr_activities", r(map[string]any{"number": number})},
		{"pr_comments_list", r(map[string]any{"number": number})},
		{"pr_merge_check", r(map[string]any{"number": number})},
		{"build_status_list", r(map[string]any{"ref": sha})},
		{"pr_tasks_list", r(map[string]any{"number": number})},
		{"rules_file_validate", r(map[string]any{"ref": "master"})},
		// writes
		{"git_branch_create", r(map[string]any{"name": "authz-new", "from": "master"})},
		{"git_branch_delete", r(map[string]any{"name": head})},
		{"git_commit_create", r(map[string]any{"branch": head, "message": "authz", "files": []map[string]any{{"operation": "create", "path": "authz.txt", "content": "x"}}})},
		{"git_tag_create", r(map[string]any{"name": "authz-tag", "target": "master"})},
		{"pr_create", r(map[string]any{"head": head, "base": "master", "title": "authz"})},
		{"pr_update", r(map[string]any{"number": number, "title": "authz"})},
		{"pr_comment", r(map[string]any{"number": number, "body": "authz"})},
		{"pr_review", r(map[string]any{"number": number, "event": "comment", "body": "authz"})},
		{"pr_merge", r(map[string]any{"number": number, "head_commit_id": sha})},
		{"pr_task_create", r(map[string]any{"number": number, "content": "authz"})},
		{"pr_task_resolve", r(map[string]any{"number": number, "task_id": taskID})},
		{"build_status_set", r(map[string]any{"sha": sha, "state": "failure", "context": "authz"})},
	}
}

func TestMCPToolAuthorization(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	auditFresh(t)

	const repo, head = "user2/repo2", "mcp-authz" // private
	all := []auth_model.AccessTokenScope{auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteIssue, auth_model.AccessTokenScopeReadOrganization}
	owner := getUserToken(t, "user2", all...)

	// a pull request with a task and a build status, so every tool has something to read or change
	hasPulls := true
	MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/repos/"+repo, &api.EditRepoOption{HasPullRequests: &hasPulls}).AddTokenAuth(owner), http.StatusOK)
	MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/"+repo+"/contents/mcp-authz.txt", map[string]string{
		"new_branch": head, "content": "YQ==", "message": "authz",
	}).AddTokenAuth(owner), http.StatusCreated)
	var pr api.PullRequest
	DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/"+repo+"/pulls", map[string]string{
		"head": head, "base": "master", "title": "authz",
	}).AddTokenAuth(owner), http.StatusCreated), &pr)
	sha := pr.Head.Sha
	ownerSession := mcpSession(t, "Bearer "+owner)
	out, errText := mcpCall(t, ownerSession, "pr_task_create", map[string]any{"repo": repo, "number": pr.Index, "content": "owner's task"})
	require.Empty(t, errText)
	taskID := int64(out["id"].(float64))
	_, errText = mcpCall(t, ownerSession, "build_status_set", map[string]any{"repo": repo, "sha": sha, "state": "success", "context": "ci"})
	require.Empty(t, errText)

	cases := mcpToolCases(repo, "privated_org", head, sha, pr.Index, taskID)
	writes := cases[slices.IndexFunc(cases, func(c mcpToolCase) bool { return c.tool == "git_branch_create" }):]
	isWrite := func(tool string) bool {
		return slices.ContainsFunc(writes, func(c mcpToolCase) bool { return c.tool == tool })
	}

	t.Run("every tool has a case", func(t *testing.T) {
		names := []string{}
		for _, c := range cases {
			names = append(names, c.tool)
		}
		listed := mcpTools(t, ownerSession)
		slices.Sort(names)
		slices.Sort(listed)
		assert.Equal(t, names, listed)
	})

	// what a refused caller could have changed
	lastLogin := regexp.MustCompile(`"last_login":"[^"]*"`)
	snapshot := func(t *testing.T) map[string]string {
		t.Helper()
		b := map[string]string{}
		for _, p := range []string{
			"/branches", "/tags", "/pulls?state=all", fmt.Sprintf("/pulls/%d", pr.Index), fmt.Sprintf("/pulls/%d/tasks", pr.Index),
			fmt.Sprintf("/issues/%d/comments", pr.Index), fmt.Sprintf("/pulls/%d/reviews", pr.Index), "/commits/" + sha + "/status", "/commits/" + head + "/status",
		} {
			body := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/"+repo+p).AddTokenAuth(owner), http.StatusOK).Body.String()
			b[p] = lastLogin.ReplaceAllString(body, "") // signing in to create a token moves it
		}
		return b
	}
	before := snapshot(t)

	// refused calls every tool of cases with token and checks that each is refused with status, returns nothing and
	// changes nothing; allowed names the tools the API lets this caller use
	refused := func(t *testing.T, token string, status int, allowed ...string) {
		t.Helper()
		s := mcpSession(t, "Bearer "+token)
		listed := mcpTools(t, s)
		for _, c := range cases {
			if c.args["repo"] == nil || !slices.Contains(listed, c.tool) || slices.Contains(allowed, c.tool) {
				continue // the organization tools are compared with the API below
			}
			out, errText := mcpCall(t, s, c.tool, c.args)
			assert.Nil(t, out, c.tool)
			assert.True(t, strings.HasPrefix(errText, fmt.Sprintf("%d ", status)), "%s: %q, want %d", c.tool, errText, status)
		}
		assert.Equal(t, before, snapshot(t))
	}

	t.Run("anonymous", func(t *testing.T) {
		for _, auth := range []string{"", "Bearer not-a-token", "token not-a-token"} {
			for _, c := range cases {
				body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": c.tool, "arguments": c.args}})
				require.NoError(t, err)
				req := NewRequestWithBody(t, "POST", "/api/mcp", strings.NewReader(string(body)))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json, text/event-stream")
				if auth != "" {
					req.Header.Set("Authorization", auth)
				}
				resp := MakeRequest(t, req, http.StatusUnauthorized)
				assert.Contains(t, resp.Header().Get("WWW-Authenticate"), "resource_metadata", c.tool)
				assert.NotContains(t, resp.Body.String(), "authz", c.tool)
			}
		}
		assert.Equal(t, before, snapshot(t))
	})

	t.Run("a user without access", func(t *testing.T) {
		// user4 sees neither the repository nor the organization: every tool answers 404, as the API does
		token := getUserToken(t, "user4", all...)
		refused(t, token, http.StatusNotFound)
		// the organization tools answer as the API does for the organization
		s := mcpSession(t, "Bearer "+token)
		for _, org := range []string{"privated_org", "org3", "no-such-org"} {
			for tool, path := range map[string]string{"git_projects_list": "/projects", "git_repos_list": "/repos"} {
				code := MakeRequest(t, NewRequest(t, "GET", "/api/v1/orgs/"+org+path).AddTokenAuth(token), NoExpectedStatus).Code
				out, errText := mcpCall(t, s, tool, map[string]any{"org": org})
				if code == http.StatusOK {
					assert.Empty(t, errText, "%s %s", tool, org)
					continue
				}
				assert.Nil(t, out, "%s %s", tool, org)
				assert.True(t, strings.HasPrefix(errText, fmt.Sprintf("%d ", code)), "%s %s: %q, want %d", tool, org, errText, code)
			}
		}
	})

	t.Run("a token limited to another repository", func(t *testing.T) {
		resp := MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/users/user2/tokens", &api.CreateAccessTokenOption{
			Name:         "mcp-authz-limited",
			Scopes:       []string{"write:repository", "write:issue"},
			Repositories: []*api.RepoTargetOption{{Owner: "user2", Name: "repo1"}},
		}).AddBasicAuth("user2"), http.StatusCreated)
		var tok api.AccessToken
		DecodeJSON(t, resp, &tok)
		refused(t, tok.Token, http.StatusNotFound)
		// the repository it names still works
		_, errText := mcpCall(t, mcpSession(t, "Bearer "+tok.Token), "git_repo_get", map[string]any{"repo": "user2/repo1"})
		assert.Empty(t, errText)
	})

	t.Run("a public-only token", func(t *testing.T) {
		refused(t, getUserToken(t, "user2", append([]auth_model.AccessTokenScope{auth_model.AccessTokenScopePublicOnly}, all...)...), http.StatusNotFound)
	})

	t.Run("a read-only collaborator", func(t *testing.T) {
		perm := "read"
		MakeRequest(t, NewRequestWithJSON(t, "PUT", "/api/v1/repos/"+repo+"/collaborators/user4", &api.AddCollaboratorOption{Permission: &perm}).AddTokenAuth(owner), http.StatusNoContent)
		defer MakeRequest(t, NewRequest(t, "DELETE", "/api/v1/repos/"+repo+"/collaborators/user4").AddTokenAuth(owner), http.StatusNoContent)
		reader := getUserToken(t, "user4", all...)
		s := mcpSession(t, "Bearer "+reader)
		for _, c := range cases {
			if !isWrite(c.tool) || slices.Contains([]string{"pr_create", "pr_comment", "pr_task_create", "pr_review"}, c.tool) {
				continue // reads, and what the API lets a reader do: like issues, these need only read access
			}
			out, errText := mcpCall(t, s, c.tool, c.args)
			assert.Nil(t, out, c.tool)
			assert.Regexp(t, `^4\d\d `, errText, c.tool)
		}
		assert.Equal(t, before, snapshot(t))
	})

	t.Run("the owner can read with the same calls", func(t *testing.T) {
		for _, c := range cases {
			if isWrite(c.tool) || c.tool == "code_search" {
				continue // the write tools change the repository (TestMCPWrite runs them); code_search is TestMCP's
			}
			args := c.args
			if c.tool == "git_projects_list" || c.tool == "git_repos_list" {
				args = map[string]any{"org": "org3"} // user2 owns org3
			}
			_, errText := mcpCall(t, ownerSession, c.tool, args)
			assert.Empty(t, errText, c.tool)
		}
	})
}

// TestMCPBotTokens checks that the access tokens bots use at /api/mcp follow gitdepo's token rules: expiry,
// revocation, the scope policy, and the reach of organization, repository and job tokens.
func TestMCPBotTokens(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	auditFresh(t)

	t.Run("repository token", func(t *testing.T) {
		owner := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization)
		var tok api.AccessToken
		DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/repo3/tokens", api.CreateOwnedAccessTokenOption{
			Name: "mcp-bot", Scopes: []string{"write:repository"}, Permission: "read",
		}).AddTokenAuth(owner), http.StatusCreated), &tok)

		since := auditMaxID(t)
		s := mcpSession(t, "Bearer "+tok.Token)
		out, errText := mcpCall(t, s, "git_repo_get", map[string]any{"repo": "org3/repo3"})
		require.Empty(t, errText)
		assert.Equal(t, "org3/repo3", out["full_name"])
		e := auditActivity(t, since, "activity.mcp.tool")
		assert.Equal(t, audit_model.CredentialAccessToken, e.CredentialType)
		assert.Equal(t, tok.ID, e.CredentialID)
		assert.EqualValues(t, 3, e.RepoID)

		// another repository of the organization, and a write beyond the token's read permission
		_, errText = mcpCall(t, s, "git_repo_get", map[string]any{"repo": "org3/repo5"})
		assert.True(t, strings.HasPrefix(errText, "404 "), errText)
		_, errText = mcpCall(t, s, "git_branch_create", map[string]any{"repo": "org3/repo3", "name": "bot"})
		assert.True(t, strings.HasPrefix(errText, "403 ") || strings.HasPrefix(errText, "404 "), errText)
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/org3/repo3/branches/bot").AddTokenAuth(owner), http.StatusNotFound)

		// a revoked token is refused at once
		MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/repos/org3/repo3/tokens/%d", tok.ID)).AddTokenAuth(owner), http.StatusNoContent)
		mcpStatus(t, "Bearer "+tok.Token, http.StatusUnauthorized)
	})

	t.Run("an expired token", func(t *testing.T) {
		token := getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository)
		mcpStatus(t, "Bearer "+token, http.StatusOK)
		tok, err := auth_model.GetAccessTokenBySHA(t.Context(), token)
		require.NoError(t, err)
		setExpiresUnix(t, &auth_model.AccessToken{}, tok.ID, timeutil.TimeStampNow().Add(-60))
		mcpStatus(t, "Bearer "+token, http.StatusUnauthorized)
	})

	t.Run("the scope policy", func(t *testing.T) {
		// tokens created before the policy is enforced
		broad := getUserToken(t, "user2", auth_model.AccessTokenScopeReadIssue, auth_model.AccessTokenScopeReadRepository)
		unrestricted := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)
		allowed := getUserToken(t, "user2", auth_model.AccessTokenScopeReadUser)

		policy := testScopePolicy
		policy.EnforceAfter = "2030-01-02"
		defer test.MockVariableValue(&setting.AccessTokenScopes, policy)()
		defer timeutil.MockUnset()
		timeutil.MockSet(time.Date(2030, 1, 2, 0, 1, 0, 0, time.UTC))

		for name, token := range map[string]string{"scope not allowed": broad, "not limited to repositories": unrestricted} {
			resp := mcpStatus(t, "Bearer "+token, http.StatusUnauthorized)
			assert.Contains(t, resp.Body.String(), "scope", name)
		}
		mcpStatus(t, "Bearer "+allowed, http.StatusOK)
	})

	t.Run("Actions job token", func(t *testing.T) {
		task := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47}) // of user5/repo4
		task.GenerateToken()
		require.NoError(t, actions_model.UpdateTask(t.Context(), task))

		since := auditMaxID(t)
		s := mcpSession(t, "Bearer "+task.Token)
		_, errText := mcpCall(t, s, "git_repo_get", map[string]any{"repo": "user5/repo4"})
		require.Empty(t, errText)
		e := auditActivity(t, since, "activity.mcp.tool")
		assert.Equal(t, audit_model.CredentialActionsTask, e.CredentialType)
		assert.Equal(t, task.ID, e.CredentialID)

		_, errText = mcpCall(t, s, "git_repo_get", map[string]any{"repo": "user2/repo2"})
		assert.True(t, strings.HasPrefix(errText, "404 "), errText)
	})
}
