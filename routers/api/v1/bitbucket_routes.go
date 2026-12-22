// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package v1

import (
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/unit"
	"forgejo.org/modules/web"
	"forgejo.org/routers/api/shared"
	"forgejo.org/routers/api/v1/bitbucket"
	apiv1_permissions "forgejo.org/routers/api/v1/permissions"
	"forgejo.org/routers/common"
	"forgejo.org/services/context"
)

// BitbucketRoutes serves the Bitbucket Data Center REST API subset under /rest (see docs/bitbucket-rest-api.md),
// with the native API's authentication, token scopes and permission checks.
func BitbucketRoutes() *web.Route {
	m := web.NewRoute()
	m.Use(bitbucket.ErrorShape)
	m.Use(shared.Middlewares()...)

	m.Group("", func() {
		for _, version := range []string{"1.0", "latest"} {
			m.Group("/api/"+version, func() {
				m.Get("/application-properties", bitbucket.ApplicationProperties)
				m.Group("/projects", func() {
					m.Get("", bitbucket.ListProjects)
					m.Get("/{projectKey}", bitbucket.GetProject)
					m.Get("/{projectKey}/repos", tokenRequiresScopes(auth_model.AccessTokenScopeCategoryRepository), bitbucket.ListProjectRepos)
				}, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryOrganization))
				m.Group("/projects/{projectKey}/repos/{repositorySlug}", func() {
					m.Get("", bitbucket.GetRepository)
					m.Group("", func() {
						m.Get("/branches", bitbucket.ListBranches)
						m.Get("/branches/default", bitbucket.GetDefaultBranch)
						m.Get("/default-branch", bitbucket.GetConfiguredDefaultBranch)
						m.Get("/tags", bitbucket.ListTags)
						m.Get("/tags/*", bitbucket.GetTag)
						m.Get("/commits", bitbucket.ListCommits)
						m.Get("/commits/{commitId}", bitbucket.GetCommit)
						m.Combo("/commits/{commitId}/builds").Get(bitbucket.GetBuildStatus).
							Post(reqToken(), bitbucket.TokenOnly, reqRepoWriter(unit.TypeCode), bitbucket.SetBuildStatus).
							Delete(reqToken(), bitbucket.TokenOnly, reqAdmin(), bitbucket.DeleteBuildStatus)
						m.Get("/browse", bitbucket.Browse)
						m.Get("/browse/*", bitbucket.Browse)
						m.Get("/raw/*", bitbucket.Raw)
						m.Group("", func() {
							m.Get("/files", bitbucket.ListFiles)
							m.Get("/files/*", bitbucket.ListFiles)
							m.Get("/commits/{commitId}/changes", bitbucket.CommitChanges)
							m.Get("/commits/{commitId}/diff", bitbucket.CommitDiff)
							m.Get("/commits/{commitId}/diff/*", bitbucket.CommitDiff)
							m.Get("/changes", bitbucket.RepoChanges)
							m.Get("/diff", bitbucket.RepoDiff)
							m.Get("/diff/*", bitbucket.RepoDiff)
							m.Get("/compare/commits", bitbucket.CompareCommits)
							m.Get("/compare/changes", bitbucket.CompareChanges)
							m.Get("/compare/diff", bitbucket.CompareDiff)
							m.Get("/compare/diff/*", bitbucket.CompareDiff)
						}, common.RateLimitAPIHeavy)
					}, reqRepoReader(unit.TypeCode), context.ReferencesGitRepo(true))
				}, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryRepository), bitbucket.RepoAssignment, repoAccess(), checkTokenPublicOnly())
			})
			// the legacy build status API: commits of any repository the request may read (or write)
			m.Group("/build-status/"+version+"/commits", func() {
				// a read sent as POST: read scope, and open in read-only maintenance (MaintenanceReadRoutes)
				m.Post("/stats", func(ctx *context.APIContext) {
					apiv1_permissions.TokenRequiresScopes(ctx, []auth_model.AccessTokenScopeCategory{auth_model.AccessTokenScopeCategoryRepository}, auth_model.Read)
				}, common.RateLimitAPIHeavy, bitbucket.LegacyMultipleBuildStats)
				m.Group("", func() {
					m.Get("/stats/{commitId}", bitbucket.LegacyBuildStats)
					m.Combo("/{commitId}").Get(bitbucket.LegacyListBuildStatuses).
						Post(reqToken(), bitbucket.TokenOnly, bitbucket.LegacySetBuildStatus)
				}, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryRepository))
			})
		}
	}, common.IPAllowlistAPI, common.CredentialUsedAPI, sudo(), common.APIActivity, common.MaintenanceAPI)

	m.NotFound(bitbucket.NotSupported)
	return m
}
