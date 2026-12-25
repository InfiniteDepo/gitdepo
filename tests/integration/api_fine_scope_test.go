// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/modules/container"
	api "forgejo.org/modules/structs"
	apiv1_permissions "forgejo.org/routers/api/v1/permissions"
	"forgejo.org/tests"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// every route of the fine scope table exists, under each repository mount, so the table can't silently go stale
func TestFineScopeRoutesExist(t *testing.T) {
	routes := container.Set[string]{}
	require.NoError(t, chi.Walk(testWebRoutes.R, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		route = strings.ReplaceAll(route, "/*/", "/")
		if len(route) > 1 {
			route = strings.TrimSuffix(route, "/")
		}
		routes.Add(method + " " + route)
		return nil
	}))
	for key := range apiv1_permissions.RepoRouteFineScopes {
		method, suffix, _ := strings.Cut(key, " ")
		for _, mount := range apiv1_permissions.RepoRouteMounts {
			route := mount + suffix
			if suffix == "/" {
				route = mount
			}
			assert.True(t, routes.Contains(method+" "+route), "%s %s", method, route)
		}
	}
	for key := range apiv1_permissions.RouteFineScopes {
		method, pattern, _ := strings.Cut(key, " ")
		assert.True(t, routes.Contains(method+" /api/v1"+pattern), key)
	}
}

func TestAPIFineScopes(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	const repo = "/api/v1/repos/user2/repo1"
	const sha = "65f1bf27bc3bf70f64657658635e66094edbcb4d"
	wikiContent := base64.StdEncoding.EncodeToString([]byte("fine"))

	tokens := map[auth_model.AccessTokenScope]string{}
	token := func(scope auth_model.AccessTokenScope) string {
		if _, ok := tokens[scope]; !ok {
			tokens[scope] = getUserToken(t, "user2", scope)
		}
		return tokens[scope]
	}

	for _, c := range []struct {
		scope  auth_model.AccessTokenScope
		method string
		path   string
		body   any
		status int
	}{
		// code
		{"code:read", "GET", repo, nil, http.StatusOK},
		{"code:read", "GET", repo + "/branches", nil, http.StatusOK},
		{"code:read", "GET", repo + "/contents/README.md", nil, http.StatusOK},
		{"code:read", "GET", "/api/v1/repos/user2/repo2/branches", nil, http.StatusOK},
		{"code:read", "POST", repo + "/branches", map[string]string{"new_branch_name": "fine-branch", "old_branch_name": "master"}, http.StatusForbidden},
		{"code:read", "GET", repo + "/pulls", nil, http.StatusForbidden},
		{"code:read", "GET", repo + "/issues", nil, http.StatusForbidden},
		{"code:read", "GET", repo + "/hooks", nil, http.StatusForbidden},
		{"code:write", "POST", repo + "/branches", map[string]string{"new_branch_name": "fine-branch", "old_branch_name": "master"}, http.StatusCreated},
		{"code:write", "GET", repo + "/branches", nil, http.StatusOK},
		{"code:write", "GET", repo + "/branch_protections", nil, http.StatusForbidden},
		{"code:write", "POST", repo + "/issues", map[string]string{"title": "fine"}, http.StatusForbidden},
		// the owner's permissions still apply: user2 can't write to user5's repository
		{"code:write", "POST", "/api/v1/repos/user5/repo4/branches", map[string]string{"new_branch_name": "fine-branch", "old_branch_name": "master"}, http.StatusForbidden},
		{"code:manage", "GET", repo + "/branch_protections", nil, http.StatusOK},
		{"code:manage", "GET", repo + "/releases", nil, http.StatusForbidden},

		// pull_request
		{"pull_request:read", "GET", repo + "/pulls", nil, http.StatusOK},
		{"pull_request:read", "GET", repo + "/pulls/2", nil, http.StatusOK},
		{"pull_request:read", "PATCH", repo + "/pulls/2", map[string]string{"title": "fine"}, http.StatusForbidden},
		{"pull_request:read", "GET", repo + "/branches", nil, http.StatusForbidden},
		{"pull_request:write", "PATCH", repo + "/pulls/2", map[string]string{"title": "fine"}, http.StatusCreated},
		{"pull_request:write", "POST", repo + "/pulls/2/merge", map[string]string{"Do": "merge"}, http.StatusForbidden},

		// commit_status
		{"commit_status:read", "GET", repo + "/commits/" + sha + "/statuses", nil, http.StatusOK},
		{"commit_status:read", "POST", repo + "/statuses/" + sha, map[string]string{"state": "success", "context": "fine"}, http.StatusForbidden},
		{"commit_status:write", "POST", repo + "/statuses/" + sha, map[string]string{"state": "success", "context": "fine"}, http.StatusCreated},
		{"commit_status:write", "GET", repo + "/pulls", nil, http.StatusForbidden},

		// release
		{"release:read", "GET", repo + "/releases", nil, http.StatusOK},
		{"release:read", "POST", repo + "/releases", map[string]string{"tag_name": "fine-release", "target_commitish": "master"}, http.StatusForbidden},
		{"release:write", "POST", repo + "/releases", map[string]string{"tag_name": "fine-release", "target_commitish": "master"}, http.StatusCreated},
		{"release:write", "DELETE", repo + "/releases/tags/fine-release", nil, http.StatusForbidden},
		{"release:manage", "DELETE", repo + "/releases/tags/fine-release", nil, http.StatusNoContent},

		// wiki
		{"wiki:read", "GET", repo + "/wiki/pages", nil, http.StatusOK},
		{"wiki:read", "POST", repo + "/wiki/new", map[string]string{"title": "fine", "content_base64": wikiContent}, http.StatusForbidden},
		{"wiki:write", "POST", repo + "/wiki/new", map[string]string{"title": "fine", "content_base64": wikiContent}, http.StatusCreated},
		{"wiki:write", "DELETE", repo + "/wiki/page/fine", nil, http.StatusForbidden},
		{"wiki:manage", "DELETE", repo + "/wiki/page/fine", nil, http.StatusNoContent},

		// actions_run
		{"actions_run:read", "GET", repo + "/actions/runs", nil, http.StatusOK},
		{"actions_run:read", "GET", repo + "/actions/secrets", nil, http.StatusForbidden},
		{"actions_run:read", "DELETE", repo + "/actions/runs?older_than=30", nil, http.StatusForbidden},

		// issue
		{"issue:read", "GET", repo + "/issues", nil, http.StatusOK},
		{"issue:read", "GET", "/api/v1/repos/issues/search", nil, http.StatusOK},
		{"issue:read", "POST", repo + "/issues", map[string]string{"title": "fine"}, http.StatusForbidden},
		{"issue:read", "GET", repo + "/pulls", nil, http.StatusForbidden},
		{"issue:write", "POST", repo + "/issues", map[string]string{"title": "fine"}, http.StatusCreated},
		{"issue:write", "POST", repo + "/labels", map[string]string{"name": "fine", "color": "#ff0000"}, http.StatusForbidden},
		{"issue:manage", "POST", repo + "/labels", map[string]string{"name": "fine", "color": "#ff0000"}, http.StatusCreated},
		{"issue:manage", "GET", repo + "/branches", nil, http.StatusForbidden},

		// category scopes work as before
		{"read:repository", "GET", repo + "/branches", nil, http.StatusOK},
		{"read:repository", "GET", repo + "/pulls", nil, http.StatusOK},
		{"read:repository", "GET", repo + "/hooks", nil, http.StatusOK},
		{"read:repository", "POST", repo + "/branches", map[string]string{"new_branch_name": "legacy-branch", "old_branch_name": "master"}, http.StatusForbidden},
		{"write:repository", "POST", repo + "/branches", map[string]string{"new_branch_name": "legacy-branch", "old_branch_name": "master"}, http.StatusCreated},
		{"write:repository", "POST", repo + "/hooks", map[string]any{"type": "gitea", "config": map[string]string{"url": "http://example.com/fine", "content_type": "json"}}, http.StatusCreated},
		{"write:repository", "GET", repo + "/issues", nil, http.StatusForbidden},
		{"read:issue", "GET", repo + "/issues", nil, http.StatusOK},
		{"read:issue", "POST", repo + "/issues", map[string]string{"title": "legacy"}, http.StatusForbidden},
		{"write:issue", "POST", repo + "/issues", map[string]string{"title": "legacy"}, http.StatusCreated},
		{"write:issue", "POST", repo + "/labels", map[string]string{"name": "legacy", "color": "#00ff00"}, http.StatusCreated},
		{"read:package", "GET", "/api/v1/packages/user2", nil, http.StatusOK},
	} {
		t.Run(fmt.Sprintf("%s %s %s", c.scope, c.method, c.path), func(t *testing.T) {
			var req *RequestWrapper
			if c.body != nil {
				req = NewRequestWithJSON(t, c.method, c.path, c.body)
			} else {
				req = NewRequest(t, c.method, c.path)
			}
			MakeRequest(t, req.AddTokenAuth(token(c.scope)), c.status)
		})
	}

	t.Run("token list shows fine scopes", func(t *testing.T) {
		tok := getUserToken(t, "user2", "code:manage", "commit_status:write")
		resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/users/user2/tokens").AddBasicAuth("user2"), http.StatusOK)
		var list api.AccessTokenList
		DecodeJSON(t, resp, &list)
		i := slices.IndexFunc(list, func(at *api.AccessToken) bool { return strings.HasSuffix(tok, at.TokenLastEight) })
		require.GreaterOrEqual(t, i, 0)
		assert.ElementsMatch(t, []string{"code:manage", "commit_status:write"}, list[i].Scopes)
	})

	t.Run("API creates fine scopes, normalized", func(t *testing.T) {
		req := NewRequestWithJSON(t, "POST", "/api/v1/users/user2/tokens", map[string]any{
			"name":   "fine-api",
			"scopes": []string{"code:read", "code:write", "pull_request:read", "read:issue", "issue:read"},
		}).AddBasicAuth("user2")
		resp := MakeRequest(t, req, http.StatusCreated)
		var created api.AccessToken
		DecodeJSON(t, resp, &created)
		assert.ElementsMatch(t, []string{"read:issue", "code:write", "pull_request:read"}, created.Scopes)
		MakeRequest(t, NewRequest(t, "GET", repo+"/branches").AddTokenAuth(created.Token), http.StatusOK)
		MakeRequest(t, NewRequest(t, "GET", repo+"/releases").AddTokenAuth(created.Token), http.StatusForbidden)
	})

	t.Run("API refuses an unknown level", func(t *testing.T) {
		req := NewRequestWithJSON(t, "POST", "/api/v1/users/user2/tokens", map[string]any{
			"name":   "fine-api-bad",
			"scopes": []string{"commit_status:manage"},
		}).AddBasicAuth("user2")
		MakeRequest(t, req, http.StatusBadRequest)
	})
}

func TestGitHTTPFineScopes(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	for _, c := range []struct {
		scope   auth_model.AccessTokenScope
		repo    string
		service string
		status  int
	}{
		{"code:read", "user2/repo2", "git-upload-pack", http.StatusOK},
		{"code:read", "user2/repo2", "git-receive-pack", http.StatusForbidden},
		{"code:write", "user2/repo2", "git-receive-pack", http.StatusOK},
		{"pull_request:manage", "user2/repo2", "git-upload-pack", http.StatusForbidden},
		{"issue:manage", "user2/repo2", "git-upload-pack", http.StatusForbidden},
		{"wiki:read", "user2/repo2", "git-upload-pack", http.StatusForbidden},
		// repo1 is public, so a clone needs no token; a push to its wiki needs wiki:write
		{"code:manage", "user2/repo1.wiki", "git-receive-pack", http.StatusForbidden},
		{"wiki:read", "user2/repo1.wiki", "git-upload-pack", http.StatusOK},
		{"wiki:read", "user2/repo1.wiki", "git-receive-pack", http.StatusForbidden},
		{"wiki:write", "user2/repo1.wiki", "git-receive-pack", http.StatusOK},
		{"read:repository", "user2/repo2", "git-upload-pack", http.StatusOK},
		{"read:repository", "user2/repo2", "git-receive-pack", http.StatusForbidden},
		{"write:repository", "user2/repo2", "git-receive-pack", http.StatusOK},
		{"write:repository", "user2/repo1.wiki", "git-receive-pack", http.StatusOK},
	} {
		t.Run(fmt.Sprintf("%s %s %s", c.scope, c.repo, c.service), func(t *testing.T) {
			token := getUserToken(t, "user2", c.scope)
			req := NewRequestf(t, "GET", "/%s.git/info/refs?service=%s", c.repo, c.service)
			req.Request.SetBasicAuth("user2", token)
			MakeRequest(t, req, c.status)
		})
	}
}

func TestPackageFineScopes(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	const pkg = "/api/packages/user2/generic/fine/1.0.0"
	const file = pkg + "/file.bin"
	read := getUserToken(t, "user2", "package:read")
	write := getUserToken(t, "user2", "package:write")
	manage := getUserToken(t, "user2", "package:manage")
	code := getUserToken(t, "user2", "code:manage")

	upload := func(token string, status int) {
		t.Helper()
		req := NewRequestWithBody(t, "PUT", file, bytes.NewReader([]byte("fine")))
		req.Request.SetBasicAuth("user2", token)
		MakeRequest(t, req, status)
	}
	request := func(method, path, token string, status int) {
		t.Helper()
		req := NewRequest(t, method, path)
		req.Request.SetBasicAuth("user2", token)
		MakeRequest(t, req, status)
	}

	upload(read, http.StatusUnauthorized)
	upload(code, http.StatusUnauthorized)
	upload(write, http.StatusCreated)
	request("GET", file, read, http.StatusOK)
	request("GET", file, code, http.StatusUnauthorized)
	request("DELETE", pkg, write, http.StatusUnauthorized)
	request("DELETE", pkg, manage, http.StatusNoContent)

	// the same through the API
	upload(write, http.StatusCreated)
	const apiPkg = "/api/v1/packages/user2/generic/fine/1.0.0"
	MakeRequest(t, NewRequest(t, "DELETE", apiPkg).AddTokenAuth(write), http.StatusForbidden)
	MakeRequest(t, NewRequest(t, "GET", apiPkg).AddTokenAuth(read), http.StatusOK)
	MakeRequest(t, NewRequest(t, "DELETE", apiPkg).AddTokenAuth(manage), http.StatusNoContent)
}
