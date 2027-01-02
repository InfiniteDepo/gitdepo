// Copyright 2022 The Gitea Authors. All rights reserved.
// Copyright 2024 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"net/url"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	"forgejo.org/models/organization"
	packages_model "forgejo.org/models/packages"
	access_model "forgejo.org/models/perm/access"
	project_model "forgejo.org/models/project"
	repo_model "forgejo.org/models/repo"
	snippet_model "forgejo.org/models/snippet"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
	"forgejo.org/modules/markup"
	"forgejo.org/modules/markup/markdown"
	"forgejo.org/modules/optional"
	project_module "forgejo.org/modules/project"
	"forgejo.org/modules/setting"
	"forgejo.org/services/context"
	funding_service "forgejo.org/services/funding"
	files_service "forgejo.org/services/repository/files"
)

// prepareContextForCommonProfile store some common data into context data for user's profile related pages (including the nav menu)
// It is designed to be fast and safe to be called multiple times in one request
func prepareContextForCommonProfile(ctx *context.Context) {
	ctx.Data["IsPackageEnabled"] = setting.Packages.Enabled
	ctx.Data["IsRepoIndexerEnabled"] = setting.Indexer.RepoIndexerEnabled
	ctx.Data["EnableFeed"] = setting.Other.EnableFeed
	ctx.Data["FeedURL"] = ctx.ContextUser.HomeLink()
}

// PrepareContextForProfileBigAvatar set the context for big avatar view on the profile page
func PrepareContextForProfileBigAvatar(ctx *context.Context) {
	prepareContextForCommonProfile(ctx)

	ctx.Data["IsModerationEnabled"] = setting.Moderation.Enabled
	ctx.Data["IsBlocked"] = ctx.Doer != nil && user_model.IsBlocked(ctx, ctx.Doer.ID, ctx.ContextUser.ID)
	ctx.Data["IsFollowing"] = ctx.Doer != nil && user_model.IsFollowing(ctx, ctx.Doer.ID, ctx.ContextUser.ID)
	ctx.Data["ShowUserEmail"] = setting.UI.ShowUserEmail && ctx.ContextUser.Email != "" && ctx.IsSigned && !ctx.ContextUser.KeepEmailPrivate
	if setting.Service.UserLocationMapURL != "" {
		ctx.Data["ContextUserLocationMapURL"] = setting.Service.UserLocationMapURL + url.QueryEscape(ctx.ContextUser.Location)
	}
	// Show OpenID URIs
	openIDs, err := user_model.GetUserOpenIDs(ctx, ctx.ContextUser.ID)
	if err != nil {
		ctx.ServerError("GetUserOpenIDs", err)
		return
	}
	ctx.Data["OpenIDs"] = openIDs
	if len(ctx.ContextUser.Description) != 0 {
		content, err := markdown.RenderString(&markup.RenderContext{
			Metas: map[string]string{"mode": "document"},
			Ctx:   ctx,
		}, ctx.ContextUser.Description)
		if err != nil {
			ctx.ServerError("RenderString", err)
			return
		}
		ctx.Data["RenderedDescription"] = content
	}

	showPrivate := ctx.IsSigned && (ctx.Doer.IsAdmin || ctx.Doer.ID == ctx.ContextUser.ID)
	orgs, err := db.Find[organization.Organization](ctx, organization.FindOrgOptions{
		UserID:         ctx.ContextUser.ID,
		IncludeLimited: ctx.IsSigned,
		IncludePrivate: showPrivate,
	})
	if err != nil {
		ctx.ServerError("FindOrgs", err)
		return
	}
	ctx.Data["Orgs"] = orgs
	ctx.Data["HasOrgsVisible"] = organization.HasOrgsVisible(ctx, orgs, ctx.Doer)

	badges, _, err := user_model.GetUserBadges(ctx, ctx.ContextUser)
	if err != nil {
		ctx.ServerError("GetUserBadges", err)
		return
	}
	ctx.Data["Badges"] = badges

	// in case the numbers are already provided by other functions, no need to query again (which is slow)
	if _, ok := ctx.Data["NumFollowers"]; !ok {
		_, ctx.Data["NumFollowers"], _ = user_model.GetUserFollowers(ctx, ctx.ContextUser, ctx.Doer, db.ListOptions{PageSize: 1, Page: 1})
	}
	if _, ok := ctx.Data["NumFollowing"]; !ok {
		_, ctx.Data["NumFollowing"], _ = user_model.GetUserFollowing(ctx, ctx.ContextUser, ctx.Doer, db.ListOptions{PageSize: 1, Page: 1})
	}
}

// FindUserProfileReadme returns the .profile repository of the context user when doer may read its code, with the
// view of its default branch when that has a README (see files_service.View.Readme) and its funding config. profileClose
// ends the use of the view. On a routed share the Git pod reads it, with one operation for a README not in the cache.
func FindUserProfileReadme(ctx *context.Context, doer *user_model.User) (profileDbRepo *repo_model.Repository, profileReadme *files_service.View, profileFunding *funding_service.RepoFunding, profileClose func()) {
	profileClose = func() {}
	profileDbRepo, err := repo_model.GetRepositoryByName(ctx, ctx.ContextUser.ID, context.OwnerProfileRepositoryName)
	if err != nil {
		if !repo_model.IsErrRepoNotExist(err) {
			log.Error("FindUserProfileReadme failed to GetRepositoryByName: %v", err)
		}
		return profileDbRepo, nil, nil, profileClose
	}
	// Don't show profile content if .profile repository is a fork or private
	if profileDbRepo.IsFork || profileDbRepo.IsPrivate {
		return nil, nil, nil, profileClose
	}
	perm, err := access_model.GetUserRepoPermission(ctx, profileDbRepo, doer)
	if err != nil || profileDbRepo.IsEmpty || !perm.CanRead(unit.TypeCode) {
		return profileDbRepo, nil, nil, profileClose
	}

	// The head of the default branch: the branch table has it for a repository on a routed share, so that its page
	// needs no repository on this instance.
	var gitRepo *git.Repository
	commitID := ""
	if gitpod.Routed(profileDbRepo.StorageShare) {
		if branch, err := git_model.GetBranch(ctx, profileDbRepo.ID, profileDbRepo.DefaultBranch); err == nil && !branch.IsDeleted {
			commitID = branch.CommitID
		}
	}
	if commitID == "" {
		if gitRepo, err = gitrepo.OpenRepository(ctx, profileDbRepo); err != nil {
			log.Error("FindUserProfileReadme failed to OpenRepository: %v", err)
			return profileDbRepo, nil, nil, profileClose
		}
		// open until the caller has read the README: every read opens git's batch processes again otherwise
		profileClose = func() { gitRepo.Close() }
		if commitID, err = gitRepo.GetBranchCommitID(profileDbRepo.DefaultBranch); err != nil {
			log.Error("FindUserProfileReadme failed to GetBranchCommitID: %v", err)
			return profileDbRepo, nil, nil, profileClose
		}
	}

	profileFunding, err = funding_service.GetFundingFromDefaultBranch(ctx, profileDbRepo, gitRepo)
	if err != nil && !funding_service.IsNotExistError(err) {
		log.Error("FindUserProfileReadme failed to GetFundingFromDefaultBranch: %v", err)
	}
	// a light view: a profile shows no commits, and its time must not grow with the history
	view, err := files_service.OpenLightView(ctx, profileDbRepo, gitRepo, commitID, "", ctx.Locale.Language())
	if err != nil {
		log.Error("FindUserProfileReadme failed to OpenView: %v", err)
		return profileDbRepo, nil, profileFunding, profileClose
	}
	if view.Readme == nil {
		view.Close()
		return profileDbRepo, nil, profileFunding, profileClose
	}
	closeRepo := profileClose
	return profileDbRepo, view, profileFunding, func() {
		view.Close()
		closeRepo()
	}
}

func RenderUserHeader(ctx *context.Context) {
	prepareContextForCommonProfile(ctx)

	_, profileReadme, _, profileClose := FindUserProfileReadme(ctx, ctx.Doer)
	defer profileClose()
	ctx.Data["HasProfileReadme"] = profileReadme != nil
}

func LoadHeaderCount(ctx *context.Context) error {
	prepareContextForCommonProfile(ctx)

	var err error

	ctx.Data["RepoCount"], err = repo_model.CountRepository(ctx, &repo_model.SearchRepoOptions{
		Actor:              ctx.Doer,
		OwnerID:            ctx.ContextUser.ID,
		Private:            ctx.IsSigned,
		Collaborate:        optional.Some(false),
		IncludeDescription: setting.UI.SearchRepoDescription,
	})
	if err != nil {
		return err
	}

	var projectType project_module.OwnerType
	if ctx.ContextUser.IsOrganization() {
		projectType = project_module.TypeOrganization
	} else {
		projectType = project_module.TypeIndividual
	}
	ctx.Data["ProjectCount"], err = db.Count[project_model.Project](ctx, project_model.SearchOptions{
		OwnerID:  ctx.ContextUser.ID,
		IsClosed: optional.Some(false),
		Type:     projectType,
	})
	if err != nil {
		return err
	}
	ctx.Data["PackageCount"], err = packages_model.CountOwnerPackages(ctx, ctx.ContextUser.ID)
	if err != nil {
		return err
	}
	if setting.Snippets.Enabled { // the tab shows only with snippets: new ones are made from the "+" menu
		ctx.Data["SnippetCount"], err = snippet_model.CountVisible(ctx, snippet_model.SearchOptions{OwnerID: ctx.ContextUser.ID, Doer: ctx.Doer})
		if err != nil {
			return err
		}
	}
	if ctx.ContextUser.IsOrganization() {
		ctx.Data["RepoGroupCount"], err = repo_model.CountVisibleRepoGroups(ctx, ctx.Doer, ctx.ContextUser.ID)
		if err != nil {
			return err
		}
	}

	return nil
}

// PrepareRepoGroupList sets the data of the shared project list: the projects, their owners and the number of
// repositories a search with opts finds in each.
func PrepareRepoGroupList(ctx *context.Context, groups []*repo_model.RepoGroup, opts *repo_model.SearchRepoOptions, owners map[int64]*user_model.User) bool {
	ids := make([]int64, 0, len(groups))
	for _, group := range groups {
		ids = append(ids, group.ID)
	}
	counts, err := repo_model.CountReposByGroup(ctx, opts, ids)
	if err != nil {
		ctx.ServerError("CountReposByGroup", err)
		return false
	}
	ctx.Data["RepoGroups"] = groups
	ctx.Data["RepoGroupOwners"] = owners
	ctx.Data["RepoGroupRepoCounts"] = counts
	return true
}
