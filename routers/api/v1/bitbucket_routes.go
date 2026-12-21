// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package v1

import (
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/unit"
	"forgejo.org/modules/web"
	"forgejo.org/routers/api/shared"
	"forgejo.org/routers/api/v1/bitbucket"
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
					}, reqRepoReader(unit.TypeCode), context.ReferencesGitRepo(true))
				}, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryRepository), bitbucket.RepoAssignment, repoAccess(), checkTokenPublicOnly())
			})
		}
	}, common.IPAllowlistAPI, common.CredentialUsedAPI, sudo(), common.APIActivity, common.MaintenanceAPI)

	m.NotFound(bitbucket.NotSupported)
	return m
}
