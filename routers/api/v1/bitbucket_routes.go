// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package v1

import (
	"net/http"
	"slices"

	auth_model "forgejo.org/models/auth"
	quota_model "forgejo.org/models/quota"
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
	m.Use(bitbucket.LimitEditBody)
	m.Use(shared.Middlewares()...)

	// as the native branch create: write access, not archived, within the owner's quota
	createBranch := slices.Clip([]any{
		reqToken(), bitbucket.TokenOnly, reqRepoWriter(unit.TypeCode), mustNotBeArchived(),
		context.EnforceQuotaAPI(quota_model.LimitSubjectSizeReposAll, context.QuotaTargetRepo),
	})
	// as the native repository edit of the default branch: repository admin
	setDefaultBranch := slices.Clip([]any{reqToken(), bitbucket.TokenOnly, reqAdmin(), mustNotBeArchived()})
	m.Group("", func() {
		for _, version := range []string{"1.0", "latest"} {
			m.Group("/api/"+version, func() {
				m.Get("/application-properties", bitbucket.ApplicationProperties)
				// users, as the native user search and profile
				m.Group("/users", func() {
					m.Get("", reqUsersExploreEnabled(), bitbucket.ListUsers)
					m.Get("/{userSlug}", bitbucket.GetUser)
				}, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryUser), reqExploreSignIn())
				// users and groups (gitdepo's user groups): site administrators, as the native admin API
				m.Group("/admin", func() {
					// creating, changing and deleting users is the native admin API's
					m.Combo("/users").Get(bitbucket.AdminListUsers).
						Post(bitbucket.NotSupported).Put(bitbucket.NotSupported).Delete(bitbucket.NotSupported)
					m.Get("/users/more-members", bitbucket.ListUserGroups)
					m.Get("/users/more-non-members", bitbucket.ListUserNonGroups)
					m.Post("/users/add-group", bitbucket.TokenOnly, bitbucket.AddUserGroup)
					m.Post("/users/add-groups", bitbucket.TokenOnly, bitbucket.AddUserGroups)
					m.Post("/users/remove-group", bitbucket.TokenOnly, bitbucket.RemoveUserGroup)
					m.Combo("/groups").Get(bitbucket.AdminListGroups).
						Post(bitbucket.TokenOnly, bitbucket.CreateGroup).
						Delete(bitbucket.TokenOnly, bitbucket.DeleteGroup)
					m.Get("/groups/more-members", bitbucket.ListGroupMembers)
					m.Get("/groups/more-non-members", bitbucket.ListGroupNonMembers)
					m.Post("/groups/add-user", bitbucket.TokenOnly, bitbucket.AddGroupMember)
					m.Post("/groups/add-users", bitbucket.TokenOnly, bitbucket.AddGroupMembers)
					m.Post("/groups/remove-user", bitbucket.TokenOnly, bitbucket.RemoveGroupMember)
				}, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryAdmin), reqToken(), reqSiteAdmin())
				m.Get("/repos", tokenRequiresScopes(auth_model.AccessTokenScopeCategoryRepository), bitbucket.SearchRepositories)
				m.Group("/projects", func() {
					m.Combo("").Get(bitbucket.ListProjects).
						Post(reqToken(), bitbucket.TokenOnly, bitbucket.ProjectCreateAssignment, reqOrgOwnership(), bitbucket.CreateProject)
					// writes and permissions are an organization owner's, as for native projects
					owner := slices.Clip([]any{reqToken(), bitbucket.ProjectAssignment, reqOrgOwnership()})
					write := slices.Clip(append([]any{bitbucket.TokenOnly}, owner...))
					m.Combo("/{projectKey}").Get(bitbucket.GetProject).
						Put(append(write, bitbucket.UpdateProject)...).
						Delete(append(write, bitbucket.DeleteProject)...)
					m.Combo("/{projectKey}/permissions/users").Get(append(owner, bitbucket.ListProjectUserPermissions)...).
						Put(append(write, bitbucket.SetProjectUserPermission)...).
						Delete(append(write, bitbucket.RevokeProjectUserPermission)...)
					m.Combo("/{projectKey}/permissions/groups").Get(append(owner, bitbucket.ListProjectGroupPermissions)...).
						Put(append(write, bitbucket.SetProjectGroupPermission)...).
						Delete(append(write, bitbucket.RevokeProjectGroupPermission)...)
					m.Combo("/{projectKey}/repos", tokenRequiresScopes(auth_model.AccessTokenScopeCategoryRepository)).Get(bitbucket.ListProjectRepos).
						Post(reqToken(), bitbucket.TokenOnly, bitbucket.ProjectAssignment,
							context.EnforceQuotaAPI(quota_model.LimitSubjectSizeReposAll, context.QuotaTargetOrg), bitbucket.CreateRepository)
				}, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryOrganization))
				m.Group("/projects/{projectKey}/repos/{repositorySlug}", func() {
					m.Combo("").Get(bitbucket.GetRepository).
						Put(reqToken(), bitbucket.TokenOnly, reqAdmin(), bitbucket.UpdateRepository).
						Delete(reqToken(), bitbucket.TokenOnly, tokenRequiresRepoOwnerScope(), reqOwner(), bitbucket.DeleteRepository)
					m.Group("/permissions", func() {
						m.Combo("/users").Get(bitbucket.ListRepoUserPermissions).
							Put(bitbucket.TokenOnly, bitbucket.SetRepoUserPermission).
							Delete(bitbucket.TokenOnly, bitbucket.RevokeRepoUserPermission)
						m.Combo("/groups").Get(bitbucket.ListRepoGroupPermissions).
							// teams and their links: organization writes
							Put(bitbucket.TokenOnly, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryOrganization), bitbucket.SetRepoGroupPermission).
							Delete(bitbucket.TokenOnly, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryOrganization), bitbucket.RevokeRepoGroupPermission)
					}, reqToken(), reqAdmin())
					m.Group("", func() {
						m.Combo("/branches").Get(bitbucket.ListBranches).
							Post(append(createBranch, bitbucket.CreateBranch(http.StatusOK))...)
						m.Combo("/branches/default").Get(bitbucket.GetDefaultBranch).Put(append(setDefaultBranch, bitbucket.SetDefaultBranch)...)
						m.Combo("/default-branch").Get(bitbucket.GetConfiguredDefaultBranch).Put(append(setDefaultBranch, bitbucket.SetDefaultBranch)...)
						m.Get("/tags", bitbucket.ListTags)
						m.Get("/tags/*", bitbucket.GetTag)
						m.Get("/commits", bitbucket.ListCommits)
						m.Get("/commits/{commitId}", bitbucket.GetCommit)
						m.Combo("/commits/{commitId}/builds").Get(bitbucket.GetBuildStatus).
							Post(reqToken(), bitbucket.TokenOnly, reqRepoWriter(unit.TypeCode), bitbucket.SetBuildStatus).
							Delete(reqToken(), bitbucket.TokenOnly, reqAdmin(), bitbucket.DeleteBuildStatus)
						m.Get("/browse", bitbucket.Browse)
						// the branch write check is the handler's, on the branch it commits to, as for the native contents API
						m.Combo("/browse/*").Get(bitbucket.Browse).Put(reqToken(), bitbucket.TokenOnly, mustNotBeArchived(),
							context.EnforceQuotaAPI(quota_model.LimitSubjectSizeReposAll, context.QuotaTargetRepo), bitbucket.EditFile)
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
					// pull requests: the native API's routes and checks (writes: the handlers' native services)
					prWrite := slices.Clip([]any{reqToken(), bitbucket.TokenOnly, mustNotBeArchived()})
					m.Group("/pull-requests", func() {
						m.Combo("").Get(bitbucket.ListPullRequests).Post(append(prWrite, bitbucket.CreatePullRequest)...)
						m.Group("/{pullRequestId}", func() {
							m.Combo("").Get(bitbucket.GetPullRequest).Put(append(prWrite, bitbucket.UpdatePullRequest)...)
							m.Post("/decline", append(prWrite, bitbucket.DeclinePullRequest)...)
							m.Post("/reopen", append(prWrite, bitbucket.ReopenPullRequest)...)
							m.Combo("/participants").Get(bitbucket.ListParticipants).Post(append(prWrite, bitbucket.AddParticipant)...)
							m.Combo("/participants/{userSlug}").Put(append(prWrite, reqPullUnlockedOrCanWrite, bitbucket.SetParticipantStatus)...).
								Delete(append(prWrite, bitbucket.RemoveParticipant)...)
							m.Combo("/approve", append(prWrite, reqPullUnlockedOrCanWrite)...).Post(bitbucket.Approve).Delete(bitbucket.Unapprove)
							m.Get("/activities", bitbucket.ListActivities)
							m.Post("/comments", append(prWrite, reqPullUnlockedOrCanWrite, bitbucket.CreateComment)...)
							m.Combo("/comments/{commentId}").Get(bitbucket.GetComment).
								Put(append(prWrite, bitbucket.UpdateComment)...).
								Delete(append(prWrite, bitbucket.DeleteComment)...)
							m.Group("", func() {
								m.Get("/changes", bitbucket.PullChanges)
								m.Get("/commits", bitbucket.PullCommits)
								m.Get("/diff", bitbucket.PullDiff)
								m.Get("/diff/*", bitbucket.PullDiff)
							}, common.RateLimitAPIHeavy)
							m.Combo("/merge").Get(reqToken(), common.RateLimitAPIHeavy, bitbucket.GetMergeStatus).
								Post(append(prWrite, context.EnforceQuotaAPI(quota_model.LimitSubjectSizeGitAll, context.QuotaTargetRepo), bitbucket.MergePullRequest)...)
						}, bitbucket.PullRequestAssignment)
					}, mustAllowPulls(), reqRepoReader(unit.TypeCode), context.ReferencesGitRepo(true))
					m.Group("/webhooks", func() {
						m.Combo("").Get(bitbucket.ListWebhooks).Post(bitbucket.TokenOnly, bitbucket.CreateWebhook)
						m.Combo("/{webhookId}").Get(bitbucket.GetWebhook).
							Put(bitbucket.TokenOnly, bitbucket.UpdateWebhook).
							Delete(bitbucket.TokenOnly, bitbucket.DeleteWebhook)
					}, reqToken(), reqAdmin(), reqWebhooksEnabled())
				}, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryRepository), bitbucket.RepoAssignment, repoAccess(), checkTokenPublicOnly())
			})
			// SSH keys: your own, and another user's for a site administrator (the handlers check that)
			m.Group("/ssh/"+version+"/keys", func() {
				m.Combo("").Get(bitbucket.ListSSHKeys).
					Post(bitbucket.TokenOnly, bitbucket.AddSSHKey).
					Delete(bitbucket.TokenOnly, bitbucket.DeleteSSHKeys)
				m.Combo("/{keyId}").Get(bitbucket.GetSSHKey).Delete(bitbucket.TokenOnly, bitbucket.DeleteSSHKey)
			}, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryUser), reqToken())
			// git: create and delete tags, through the release service (protected tags apply)
			m.Group("/git/"+version+"/projects/{projectKey}/repos/{repositorySlug}/tags", func() {
				m.Post("", context.EnforceQuotaAPI(quota_model.LimitSubjectSizeReposAll, context.QuotaTargetRepo), common.RateLimitAPIHeavy, bitbucket.CreateTag)
				m.Delete("/*", bitbucket.DeleteTag)
			}, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryRepository), bitbucket.RepoAssignment, repoAccess(), checkTokenPublicOnly(),
				reqRepoReader(unit.TypeCode), context.ReferencesGitRepo(true),
				reqToken(), bitbucket.TokenOnly, reqRepoWriter(unit.TypeCode), mustNotBeArchived())
			// branch-utils: create and delete branches
			m.Group("/branch-utils/"+version+"/projects/{projectKey}/repos/{repositorySlug}", func() {
				m.Combo("/branches").Post(append(createBranch, bitbucket.CreateBranch(http.StatusCreated))...).
					Delete(reqToken(), bitbucket.TokenOnly, reqRepoWriter(unit.TypeCode), mustNotBeArchived(), bitbucket.DeleteBranch)
			}, tokenRequiresScopes(auth_model.AccessTokenScopeCategoryRepository), bitbucket.RepoAssignment, repoAccess(), checkTokenPublicOnly(),
				reqRepoReader(unit.TypeCode), context.ReferencesGitRepo(true))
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

			// branch rules (branch permissions, default reviewers, required builds): repository admins, and
			// organization owners for a project, as the native branch protection API
			repoRules := []any{
				tokenRequiresScopes(auth_model.AccessTokenScopeCategoryRepository), bitbucket.RepoAssignment, repoAccess(),
				checkTokenPublicOnly(), reqToken(), reqAdmin(),
			}
			projectRules := []any{tokenRequiresScopes(auth_model.AccessTokenScopeCategoryOrganization), reqToken(), bitbucket.ProjectAssignment, reqOrgOwnership()}
			repoWrite := slices.Clip([]any{bitbucket.TokenOnly, mustNotBeArchived()})
			projectWrite := slices.Clip([]any{bitbucket.TokenOnly})
			restrictions := func(write []any) func() {
				return func() {
					m.Combo("/restrictions").Get(bitbucket.ListRestrictions).Post(append(write, bitbucket.CreateRestrictions)...)
					m.Combo("/restrictions/{id}").Get(bitbucket.GetRestriction).Delete(append(write, bitbucket.DeleteRestriction)...)
				}
			}
			reviewers := func(write []any) func() {
				return func() {
					m.Get("/conditions", bitbucket.ListReviewerConditions)
					m.Post("/condition", append(write, bitbucket.CreateReviewerCondition)...)
					m.Combo("/condition/{id}").Put(append(write, bitbucket.UpdateReviewerCondition)...).
						Delete(append(write, bitbucket.DeleteReviewerCondition)...)
				}
			}
			m.Group("/branch-permissions/"+map[string]string{"1.0": "2.0", "latest": "latest"}[version]+"/projects/{projectKey}", func() {
				m.Group("", restrictions(projectWrite), projectRules...)
				m.Group("/repos/{repositorySlug}", restrictions(repoWrite), repoRules...)
			})
			m.Group("/default-reviewers/"+version+"/projects/{projectKey}", func() {
				m.Group("", reviewers(projectWrite), projectRules...)
				m.Group("/repos/{repositorySlug}", reviewers(repoWrite), repoRules...)
			})
			m.Group("/required-builds/"+version+"/projects/{projectKey}/repos/{repositorySlug}", func() {
				m.Get("/conditions", bitbucket.ListRequiredBuilds)
				m.Post("/condition", append(repoWrite, bitbucket.CreateRequiredBuild)...)
				m.Combo("/condition/{id}").Put(append(repoWrite, bitbucket.UpdateRequiredBuild)...).
					Delete(append(repoWrite, bitbucket.DeleteRequiredBuild)...)
			}, repoRules...)
		}
	}, common.IPAllowlistAPI, common.CredentialUsedAPI, sudo(), common.APIActivity, common.MaintenanceAPI)

	m.NotFound(bitbucket.NotSupported)
	return m
}

// reqPullUnlockedOrCanWrite is the native review check (reqIssueUnlockedOrCanWrite) on the pull request of the
// request.
func reqPullUnlockedOrCanWrite(ctx *context.APIContext) {
	if pr := bitbucket.Pull(ctx); pr != nil {
		apiv1_permissions.ReqIssueUnlockedOrCanWrite(ctx, pr.Issue)
	}
}
