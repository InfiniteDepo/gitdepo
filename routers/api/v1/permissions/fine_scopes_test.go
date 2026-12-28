// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package permissions

import (
	"net/http"
	"strings"
	"testing"

	auth_model "forgejo.org/models/auth"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A route of a write method never names a read level, so a category read scope never reaches it through the lists.
func TestFineScopeRoutes(t *testing.T) {
	for _, list := range []map[string]auth_model.AccessTokenScope{RepoRouteFineScopes, RouteFineScopes} {
		for route, scope := range list {
			method, pattern, ok := strings.Cut(route, " ")
			require.True(t, ok, route)
			assert.True(t, strings.HasPrefix(pattern, "/"), route)
			_, fine := auth_model.FineScopeCategory(scope)
			require.True(t, fine, route)
			switch method {
			case http.MethodGet:
			case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
				assert.GreaterOrEqual(t, auth_model.FineScopeLevel(scope), auth_model.Write, route)
			default:
				assert.Fail(t, "unexpected method", route)
			}
		}
	}
}

func TestFineScopeForRoute(t *testing.T) {
	for _, mount := range RepoRouteMounts {
		assert.Equal(t, auth_model.AccessTokenScopeCodeRead, FineScopeForRoute("GET", mount+"/contents/*"))
		assert.Equal(t, auth_model.AccessTokenScopeCodeRead, FineScopeForRoute("HEAD", mount+"/contents/*"))
		assert.Equal(t, auth_model.AccessTokenScopeCodeRead, FineScopeForRoute("GET", mount))
		assert.Equal(t, auth_model.AccessTokenScopeCodeWrite, FineScopeForRoute("PUT", mount+"/contents/*"))
		assert.Equal(t, auth_model.AccessTokenScopePullRequestManage, FineScopeForRoute("POST", mount+"/pulls/{index}/merge"))
		assert.Empty(t, FineScopeForRoute("PATCH", mount), "repository settings are not covered")
		assert.Empty(t, FineScopeForRoute("GET", mount+"/hooks"))
		assert.Empty(t, FineScopeForRoute("OPTIONS", mount+"/contents/*"))
		assert.Empty(t, FineScopeForRoute("GET", mount+"x/contents/*"))
	}
	assert.Equal(t, auth_model.AccessTokenScopePackageManage, FineScopeForRoute("DELETE", "/api/v1/packages/{username}/{type}/{name}/{version}"))
	assert.Equal(t, auth_model.AccessTokenScopeIssueRead, FineScopeForRoute("GET", "/api/v1/repos/issues/search"))
	assert.Empty(t, FineScopeForRoute("GET", "/api/v1/user"))
	assert.Empty(t, FineScopeForRoute("GET", "/contents/*"))
}

// Releases have no fine-grained scope, and creating, editing or deleting a protection rule is a repository setting:
// neither may come back into the lists unnoticed.
func TestRoutesWithoutFineScope(t *testing.T) {
	for route := range RepoRouteFineScopes {
		method, pattern, _ := strings.Cut(route, " ")
		assert.False(t, strings.HasPrefix(pattern, "/releases"), route)
		if method != http.MethodGet {
			assert.NotContains(t, pattern, "_protections", route)
		}
	}
	for route := range RouteFineScopes {
		method, pattern, _ := strings.Cut(route, " ")
		assert.NotContains(t, pattern, "/releases", route)
		if method != http.MethodGet {
			assert.NotContains(t, pattern, "_protections", route)
		}
	}
	for _, mount := range RepoRouteMounts {
		for _, method := range []string{"POST", "PATCH", "DELETE"} {
			for _, suffix := range []string{"/branch_protections", "/branch_protections/{name}", "/tag_protections", "/tag_protections/{id}"} {
				assert.Empty(t, FineScopeForRoute(method, mount+suffix), "%s %s", method, suffix)
			}
		}
		assert.Equal(t, auth_model.AccessTokenScopeCodeManage, FineScopeForRoute("GET", mount+"/branch_protections"))
		assert.Equal(t, auth_model.AccessTokenScopeCodeManage, FineScopeForRoute("GET", mount+"/tag_protections/{id}"))
	}
}

// Every route that merges a pull request, now or later, also needs code:write.
func TestMergeRoutesAlsoNeedCodeWrite(t *testing.T) {
	for route := range RepoRouteAlsoCodeWrite {
		assert.Equal(t, auth_model.AccessTokenScopePullRequestManage, RepoRouteFineScopes[route], route)
	}
	for route := range RepoRouteFineScopes {
		method, pattern, _ := strings.Cut(route, " ")
		merges := method == http.MethodPost && strings.HasPrefix(pattern, "/pulls/") && strings.Contains(pattern, "/merge")
		assert.Equal(t, merges, RepoRouteAlsoCodeWrite[route], route)
	}
	for _, mount := range RepoRouteMounts {
		for _, suffix := range []string{"/pulls/{index}/merge", "/pulls/{index}/merge-queue", "/pulls/{index}/stack/merge-queue"} {
			assert.Equal(t, auth_model.AccessTokenScopeCodeWrite, AlsoRequiredScopeForRoute("POST", mount+suffix), suffix)
		}
		// cancelling an auto merge, leaving the queue and reading write no code
		assert.Empty(t, AlsoRequiredScopeForRoute("DELETE", mount+"/pulls/{index}/merge"))
		assert.Empty(t, AlsoRequiredScopeForRoute("DELETE", mount+"/pulls/{index}/merge-queue"))
		assert.Empty(t, AlsoRequiredScopeForRoute("GET", mount+"/pulls/{index}/merge"))
		assert.Empty(t, AlsoRequiredScopeForRoute("POST", mount+"/pulls"))
		assert.Empty(t, AlsoRequiredScopeForRoute("POST", mount+"x/pulls/{index}/merge"))
	}
	assert.Empty(t, AlsoRequiredScopeForRoute("POST", "/pulls/{index}/merge"))
	assert.Empty(t, AlsoRequiredScopeForRoute("GET", "/api/v1/user"))
}

func TestScopeAllows(t *testing.T) {
	repo := []auth_model.AccessTokenScopeCategory{auth_model.AccessTokenScopeCategoryRepository}
	issue := []auth_model.AccessTokenScopeCategory{auth_model.AccessTokenScopeCategoryIssue}
	orgRepo := []auth_model.AccessTokenScopeCategory{auth_model.AccessTokenScopeCategoryOrganization, auth_model.AccessTokenScopeCategoryRepository}
	for _, c := range []struct {
		scope      auth_model.AccessTokenScope
		categories []auth_model.AccessTokenScopeCategory
		level      auth_model.AccessTokenScopeLevel
		fine       auth_model.AccessTokenScope
		allow      bool
	}{
		// category scopes as before, with or without a fine-grained scope for the route
		{"read:repository", repo, auth_model.Read, "", true},
		{"read:repository", repo, auth_model.Read, "code:read", true},
		{"read:repository", repo, auth_model.Write, "", false},
		{"read:repository", repo, auth_model.Write, "code:write", false},
		{"read:repository", repo, auth_model.Write, "code:manage", false},
		{"write:repository", repo, auth_model.Write, "code:manage", true},
		{"read:issue", repo, auth_model.Read, "code:read", false},
		{"write:issue", issue, auth_model.Write, "issue:manage", true},
		{"read:issue", issue, auth_model.Write, "issue:write", false},
		// fine-grained scopes only where the route names them, at their level
		{"code:read", repo, auth_model.Read, "", false},
		{"code:read", repo, auth_model.Read, "code:read", true},
		{"code:manage", repo, auth_model.Read, "code:read", true},
		{"code:read", repo, auth_model.Write, "code:write", false},
		{"code:write", repo, auth_model.Write, "code:write", true},
		{"code:write", repo, auth_model.Write, "code:manage", false},
		{"pull_request:manage", repo, auth_model.Read, "code:read", false},
		{"code:manage", issue, auth_model.Read, "code:read", false},
		{"issue:write", issue, auth_model.Write, "issue:write", true},
		// a fine-grained scope stands in for its own category only
		{"code:read", orgRepo, auth_model.Read, "code:read", false},
		{"code:read,read:organization", orgRepo, auth_model.Read, "code:read", true},
		// a read level named for a write request never counts
		{"code:read", repo, auth_model.Write, "code:read", false},
		{"all", repo, auth_model.Write, "code:manage", true},
	} {
		allow, err := ScopeAllows(c.scope, c.categories, c.level, c.fine)
		require.NoError(t, err)
		assert.Equal(t, c.allow, allow, "%s %v %v %s", c.scope, c.categories, c.level, c.fine)
	}

	_, err := ScopeAllows("read:repository", repo, auth_model.Read, "read:repository")
	require.Error(t, err)
}
