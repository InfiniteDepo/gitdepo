// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package permissions

import (
	"net/http"
	"strings"

	auth_model "forgejo.org/models/auth"
)

// RepoRouteMounts are the prefixes every repository route is mounted at (mountRepoRoutes in routers/api/v1/api.go).
var RepoRouteMounts = []string{
	"/api/v1/repos/{username}/{reponame}",
	"/api/v1/repos/{username}/{groupname}/{reponame}/-",
	"/api/v1/repositories/{repo_id}",
}

// RepoRouteFineScopes names the fine-grained scope that may stand in for the category scope of a repository route,
// keyed by "METHOD suffix" (the route pattern after the repository mount, "/" for the repository itself). A route
// that is not listed needs its category scope, as before. A write method never names a read level
// (TestFineScopeRoutes), so a token's category read scope never reaches a write route through this list.
var RepoRouteFineScopes = map[string]auth_model.AccessTokenScope{}

// RouteFineScopes is RepoRouteFineScopes for routes outside the repository mounts, keyed by "METHOD pattern" with the
// pattern after /api/v1.
var RouteFineScopes = map[string]auth_model.AccessTokenScope{}

// RepoRouteAlsoCodeWrite lists the repository routes that merge a pull request, now or later (auto merge, the merge
// queue), keyed like RepoRouteFineScopes. A merge writes the target branch, so a token needs code:write there on top
// of the route's own scope, as on GitHub. The repository category scope holds code:write, so category tokens are
// unaffected. Cancelling an auto merge or leaving the queue writes no code and is not listed.
var RepoRouteAlsoCodeWrite = map[string]bool{
	"POST /pulls/{index}/merge":             true,
	"POST /pulls/{index}/merge-queue":       true,
	"POST /pulls/{index}/stack/merge-queue": true,
}

func addFineScope(list map[string]auth_model.AccessTokenScope, scope auth_model.AccessTokenScope, routes ...string) {
	for _, r := range routes {
		if _, ok := list[r]; ok {
			panic("duplicate fine scope route " + r)
		}
		list[r] = scope
	}
}

func init() {
	repo := func(scope auth_model.AccessTokenScope, routes ...string) {
		addFineScope(RepoRouteFineScopes, scope, routes...)
	}

	repo(auth_model.AccessTokenScopeCodeRead,
		"GET /", "GET /raw/*", "GET /media/*", "GET /archive/*", "GET /compare/*", "GET /languages",
		"GET /editorconfig/{filename}", "GET /{ball_type:tarball|zipball|bundle}/*",
		"GET /branches", "GET /branches/*", "GET /tags", "GET /tags/*", "GET /commits",
		"GET /contents", "GET /contents/*",
		"GET /git/commits/{sha}", "GET /git/commits/{sha}.{diffType:diff|patch}", "GET /git/refs", "GET /git/refs/*",
		"GET /git/trees/{sha}", "GET /git/blobs", "GET /git/blobs/{sha}", "GET /git/tags/{sha}", "GET /git/notes/{sha}")
	repo(auth_model.AccessTokenScopeCodeWrite,
		"POST /branches", "PATCH /branches/*", "DELETE /branches/*", "POST /branches/delete",
		"POST /tags", "DELETE /tags/*", "PATCH /git/refs/*",
		"POST /contents", "POST /contents/*", "PUT /contents/*", "DELETE /contents/*", "POST /diffpatch",
		"POST /git/notes/{sha}", "DELETE /git/notes/{sha}")
	// Reading protection rules only: creating, editing and deleting them is a repository setting, so those routes are
	// not listed and need write:repository (TestProtectionWritesHaveNoFineScope).
	repo(auth_model.AccessTokenScopeCodeManage,
		"GET /branch_protections", "GET /branch_protections/{name}", "GET /tag_protections", "GET /tag_protections/{id}")

	repo(auth_model.AccessTokenScopePullRequestRead,
		"GET /pulls", "GET /pulls/pinned", "GET /pulls/{index}", "GET /pulls/{index}.{diffType:diff|patch}",
		"GET /pulls/{index}/commits", "GET /pulls/{index}/files", "GET /pulls/{index}/approvals",
		"GET /pulls/{index}/stack", "GET /pulls/{index}/merge-check", "GET /pulls/{index}/merge",
		"GET /pulls/{index}/tasks", "GET /pulls/{index}/reviews", "GET /pulls/{index}/reviews/{id}",
		"GET /pulls/{index}/reviews/{id}/comments", "GET /pulls/{index}/reviews/{id}/comments/{comment}",
		"GET /pulls/{base}/*", "GET /merge-queue/*", "GET /commits/{ref}/pull")
	repo(auth_model.AccessTokenScopePullRequestWrite,
		"POST /pulls", "PATCH /pulls/{index}",
		"POST /pulls/{index}/tasks", "PATCH /pulls/{index}/tasks/{id}", "DELETE /pulls/{index}/tasks/{id}",
		"POST /pulls/{index}/reviews", "POST /pulls/{index}/reviews/{id}", "DELETE /pulls/{index}/reviews/{id}",
		"POST /pulls/{index}/reviews/{id}/comments", "DELETE /pulls/{index}/reviews/{id}/comments/{comment}",
		"POST /pulls/{index}/requested_reviewers", "DELETE /pulls/{index}/requested_reviewers")
	repo(auth_model.AccessTokenScopePullRequestManage,
		"POST /pulls/{index}/merge", "DELETE /pulls/{index}/merge",
		"POST /pulls/{index}/merge-queue", "DELETE /pulls/{index}/merge-queue", "POST /pulls/{index}/stack/merge-queue",
		"POST /pulls/{index}/reviews/{id}/dismissals", "POST /pulls/{index}/reviews/{id}/undismissals")

	repo(auth_model.AccessTokenScopeCommitStatusRead,
		"GET /statuses/{sha}", "GET /commits/{ref}/status", "GET /commits/{ref}/statuses")
	repo(auth_model.AccessTokenScopeCommitStatusWrite, "POST /statuses/{sha}")

	repo(auth_model.AccessTokenScopeWikiRead,
		"GET /wiki/page/{pageName}", "GET /wiki/revisions/{pageName}", "GET /wiki/pages")
	repo(auth_model.AccessTokenScopeWikiWrite, "PATCH /wiki/page/{pageName}", "POST /wiki/new")
	repo(auth_model.AccessTokenScopeWikiManage, "DELETE /wiki/page/{pageName}")

	repo(auth_model.AccessTokenScopeActionsRunRead,
		"GET /actions/tasks", "GET /actions/artifacts", "GET /actions/artifacts/{artifact_id}",
		"GET /actions/artifacts/{artifact_id}/zip", "GET /actions/jobs/{job_id}", "GET /actions/jobs/{job_id}/logs",
		"GET /actions/runs", "GET /actions/runs/{run_id}", "GET /actions/runs/{run_id}/jobs",
		"GET /actions/runs/{run_id}/logs", "GET /actions/runs/{run_id}/artifacts")
	repo(auth_model.AccessTokenScopeActionsRunWrite,
		"POST /actions/jobs/{job_id}/rerun", "POST /actions/runs/{run_id}/cancel", "POST /actions/runs/{run_id}/rerun",
		"POST /actions/workflows/{workflowfilename}/dispatches",
		"GET /actions/scheduled-runs", "DELETE /actions/scheduled-runs/{id}")
	repo(auth_model.AccessTokenScopeActionsRunManage,
		"DELETE /actions/artifacts/{artifact_id}", "DELETE /actions/runs", "DELETE /actions/runs/{run_id}",
		"POST /actions/runs/{run_id}/keep", "DELETE /actions/runs/{run_id}/keep")

	repo(auth_model.AccessTokenScopeIssueRead,
		"GET /issues", "GET /issues/pinned", "GET /issues/comments", "GET /issues/comments/{id}",
		"GET /issues/comments/{id}/reactions", "GET /issues/comments/{id}/assets",
		"GET /issues/comments/{id}/assets/{attachment_id}", "GET /issues/{index}", "GET /issues/{index}/comments",
		"GET /issues/{index}/timeline", "GET /issues/{index}/labels", "GET /issues/{index}/times",
		"GET /issues/{index}/subscriptions", "GET /issues/{index}/subscriptions/check", "GET /issues/{index}/reactions",
		"GET /issues/{index}/assets", "GET /issues/{index}/assets/{attachment_id}", "GET /issues/{index}/dependencies",
		"GET /issues/{index}/blocks", "GET /labels", "GET /labels/{id}", "GET /milestones", "GET /milestones/{id}")
	repo(auth_model.AccessTokenScopeIssueWrite,
		"POST /issues", "PATCH /issues/comments/{id}", "DELETE /issues/comments/{id}",
		"POST /issues/comments/{id}/reactions", "DELETE /issues/comments/{id}/reactions",
		"POST /issues/comments/{id}/assets", "PATCH /issues/comments/{id}/assets/{attachment_id}",
		"DELETE /issues/comments/{id}/assets/{attachment_id}",
		"PATCH /issues/{index}", "POST /issues/{index}/comments", "PATCH /issues/{index}/comments/{id}",
		"DELETE /issues/{index}/comments/{id}",
		"POST /issues/{index}/labels", "PUT /issues/{index}/labels", "DELETE /issues/{index}/labels",
		"DELETE /issues/{index}/labels/{identifier}",
		"POST /issues/{index}/times", "DELETE /issues/{index}/times", "DELETE /issues/{index}/times/{id}",
		"POST /issues/{index}/deadline", "POST /issues/{index}/stopwatch/start", "POST /issues/{index}/stopwatch/stop",
		"DELETE /issues/{index}/stopwatch/delete",
		"PUT /issues/{index}/subscriptions/{user}", "DELETE /issues/{index}/subscriptions/{user}",
		"POST /issues/{index}/reactions", "DELETE /issues/{index}/reactions",
		"POST /issues/{index}/assets", "PATCH /issues/{index}/assets/{attachment_id}",
		"DELETE /issues/{index}/assets/{attachment_id}",
		"POST /issues/{index}/dependencies", "DELETE /issues/{index}/dependencies",
		"POST /issues/{index}/blocks", "DELETE /issues/{index}/blocks")
	repo(auth_model.AccessTokenScopeIssueManage,
		"DELETE /issues/{index}", "POST /issues/{index}/pin", "DELETE /issues/{index}/pin",
		"PATCH /issues/{index}/pin/{position}", "PUT /issues/{index}/lock", "DELETE /issues/{index}/lock",
		"POST /labels", "PATCH /labels/{id}", "DELETE /labels/{id}",
		"POST /milestones", "PATCH /milestones/{id}", "DELETE /milestones/{id}")

	other := func(scope auth_model.AccessTokenScope, routes ...string) {
		addFineScope(RouteFineScopes, scope, routes...)
	}
	other(auth_model.AccessTokenScopeIssueRead, "GET /repos/issues/search")
	other(auth_model.AccessTokenScopePackageRead,
		"GET /packages/{username}", "GET /packages/{username}/{type}/{name}/{version}",
		"GET /packages/{username}/{type}/{name}/{version}/files")
	other(auth_model.AccessTokenScopePackageWrite,
		"POST /packages/{username}/{type}/{name}/-/link/{repo_name}",
		"POST /packages/{username}/{type}/{name}/-/link/{project}/{repo_name}",
		"POST /packages/{username}/{type}/{name}/-/unlink")
	other(auth_model.AccessTokenScopePackageManage, "DELETE /packages/{username}/{type}/{name}/{version}")
}

// repoRouteKey returns the key of RepoRouteFineScopes for the request's method and route pattern, "" outside the
// repository mounts.
func repoRouteKey(method, pattern string) string {
	for _, mount := range RepoRouteMounts {
		if suffix, ok := strings.CutPrefix(pattern, mount); ok && (suffix == "" || suffix[0] == '/') {
			if suffix == "" {
				suffix = "/"
			}
			return method + " " + suffix
		}
	}
	return ""
}

// FineScopeForRoute returns the fine-grained scope listed for the request's method and route pattern, "" if none.
func FineScopeForRoute(method, pattern string) auth_model.AccessTokenScope {
	if method == http.MethodHead {
		method = http.MethodGet
	}
	if key := repoRouteKey(method, pattern); key != "" {
		return RepoRouteFineScopes[key]
	}
	if rest, ok := strings.CutPrefix(pattern, "/api/v1/"); ok {
		return RouteFineScopes[method+" /"+rest]
	}
	return ""
}

// AlsoRequiredScopeForRoute returns the scope a token must hold on top of the route's own, "" if none
// (see RepoRouteAlsoCodeWrite).
func AlsoRequiredScopeForRoute(method, pattern string) auth_model.AccessTokenScope {
	if RepoRouteAlsoCodeWrite[repoRouteKey(method, pattern)] {
		return auth_model.AccessTokenScopeCodeWrite
	}
	return ""
}
