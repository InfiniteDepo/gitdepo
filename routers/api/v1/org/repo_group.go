// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package org

import (
	"errors"
	"net/http"

	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/log"
	"forgejo.org/modules/optional"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/routers/api/v1/utils"
	"forgejo.org/services/auth"
	"forgejo.org/services/context"
	"forgejo.org/services/convert"
	"forgejo.org/services/repomove"
	repo_service "forgejo.org/services/repository"

	"xorm.io/builder"
)

// projectNameTaken is the one answer for a name held by any repository (of any visibility, or trashed) or project.
const projectNameTaken = "the name is not available"

// projectRepoSearchOptions are the options of the organization's repository lists in the API.
func projectRepoSearchOptions(ctx *context.APIContext) *repo_model.SearchRepoOptions {
	return ProjectRepoSearchOptions(ctx, ctx.Org().Organization.ID)
}

// ProjectRepoSearchOptions are the options of an organization's repository lists in the API; orgID 0 is every
// owner.
func ProjectRepoSearchOptions(ctx *context.APIContext, orgID int64) *repo_model.SearchRepoOptions {
	return &repo_model.SearchRepoOptions{
		OwnerID:              orgID,
		Collaborate:          optional.Some(false),
		Private:              ctx.IsSigned() && !ctx.PublicOnly(),
		Actor:                ctx.Doer(),
		AuditorView:          auth.IsHeldByUser(ctx.Authentication()),
		AuthorizationReducer: ctx.Reducer(),
	}
}

// visibleProjectCond is the web's rule (VisibleRepoGroupCond) for the projects of the organization. A token limited
// to public or specific repositories sees only the projects holding a repository it reaches, never through
// membership.
func visibleProjectCond(ctx *context.APIContext) builder.Cond {
	return VisibleProjectCond(ctx, ctx.Org().Organization.ID)
}

// VisibleProjectCond is visibleProjectCond for the projects of one organization, or of every organization (orgID
// 0).
func VisibleProjectCond(ctx *context.APIContext, orgID int64) builder.Cond {
	cond := repo_model.VisibleRepoGroupCond(ctx.Doer())
	if orgID != 0 {
		cond = cond.And(builder.Eq{"`repo_group`.owner_id": orgID})
	}
	if !utils.IsOrgWideToken(ctx) {
		cond = cond.And(builder.In("`repo_group`.id", builder.Select("group_id").From("repository").
			Where(repo_model.SearchRepositoryCondition(ProjectRepoSearchOptions(ctx, orgID)))))
	}
	return cond
}

// visibleProject returns the project `{id}` if the doer may see it; otherwise it answers the plain 404.
func visibleProject(ctx *context.APIContext) *repo_model.RepoGroup {
	group := new(repo_model.RepoGroup)
	has, err := db.GetEngine(ctx).Where(visibleProjectCond(ctx)).And(builder.Eq{"`repo_group`.id": ctx.ParamsInt64(":id")}).Get(group)
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "visibleProject", err)
		return nil
	} else if !has {
		ctx.NotFound()
		return nil
	}
	return group
}

// ownedProject returns the project `{id}` for a write by an organization owner; reqOrgOwnership ran before, so
// someone else can't probe IDs.
func ownedProject(ctx *context.APIContext) *repo_model.RepoGroup {
	if !orgWideToken(ctx) {
		return nil
	}
	group, err := repo_model.GetRepoGroupByID(ctx, ctx.Org().Organization.ID, ctx.ParamsInt64(":id"))
	if errors.Is(err, repo_model.ErrRepoGroupNotExist) {
		ctx.NotFound()
		return nil
	} else if err != nil {
		ctx.Error(http.StatusInternalServerError, "GetRepoGroupByID", err)
		return nil
	}
	return group
}

func projectWriteError(ctx *context.APIContext, err error) {
	switch {
	case repo_model.IsErrRepoAlreadyExist(err), repo_model.IsErrRepoFilesAlreadyExist(err):
		ctx.Error(http.StatusConflict, "", projectNameTaken)
	case errors.Is(err, repo_model.ErrRepoGroupNotEmpty):
		ctx.Error(http.StatusConflict, "", "the project still holds repositories")
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusUnprocessableEntity, "", err.Error())
	default:
		ctx.Error(http.StatusInternalServerError, "", err)
	}
}

// ListProjects lists the organization's projects the doer can see
func ListProjects(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/projects organization orgListProjects
	// ---
	// summary: List the organization's projects the doer can see
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: q
	//   in: query
	//   description: part of the project name
	//   type: string
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/ProjectList"
	//   "404":
	//     "$ref": "#/responses/notFound"

	listOptions := utils.GetListOptions(ctx)
	groups, count, err := repo_model.FindRepoGroups(ctx, visibleProjectCond(ctx), 0, ctx.FormTrim("q"), listOptions)
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "FindRepoGroups", err)
		return
	}
	projects := make([]*api.Project, 0, len(groups))
	for _, group := range groups {
		projects = append(projects, convert.ToProject(group, ctx.Org().Organization.Name))
	}
	ctx.SetLinkHeader(int(count), listOptions.PageSize)
	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, projects)
}

// GetProject gets a project of the organization
func GetProject(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/projects/{id} organization orgGetProject
	// ---
	// summary: Get a project of the organization
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the project
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/Project"
	//   "404":
	//     "$ref": "#/responses/notFound"

	if group := visibleProject(ctx); group != nil {
		ctx.JSON(http.StatusOK, convert.ToProject(group, ctx.Org().Organization.Name))
	}
}

// ListProjectRepos lists the repositories of a project the doer can see
func ListProjectRepos(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/projects/{id}/repos organization orgListProjectRepos
	// ---
	// summary: List the repositories of a project the doer can see
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the project
	//   type: integer
	//   format: int64
	//   required: true
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/RepositoryList"
	//   "404":
	//     "$ref": "#/responses/notFound"

	group := visibleProject(ctx)
	if group == nil {
		return
	}
	opts := projectRepoSearchOptions(ctx)
	opts.GroupID = group.ID
	opts.ListOptions = utils.GetListOptions(ctx)
	opts.OrderBy = db.SearchOrderByAlphabetically
	repos, count, err := repo_model.SearchRepository(ctx, opts)
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "SearchRepository", err)
		return
	}
	if err := repos.LoadAttributes(ctx); err != nil {
		ctx.Error(http.StatusInternalServerError, "LoadAttributes", err)
		return
	}
	apiRepos := make([]*api.Repository, 0, len(repos))
	for _, repo := range repos {
		permission, err := access_model.GetUserRepoPermissionWithReducer(ctx, repo, ctx.Doer(), ctx.Reducer())
		if err != nil {
			ctx.Error(http.StatusInternalServerError, "GetUserRepoPermissionWithReducer", err)
			return
		}
		if permission.HasAccess() {
			apiRepos = append(apiRepos, convert.ToRepo(ctx, repo, permission))
		}
	}
	ctx.SetLinkHeader(int(count), opts.PageSize)
	ctx.SetTotalCountHeader(count)
	ctx.JSON(http.StatusOK, apiRepos)
}

// CreateProject creates a project in the organization
func CreateProject(ctx *context.APIContext) {
	// swagger:operation POST /orgs/{org}/projects organization orgCreateProject
	// ---
	// summary: Create a project in the organization
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/CreateProjectOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/Project"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"

	if !orgWideToken(ctx) {
		return
	}
	form := web.GetForm(ctx).(*api.CreateProjectOption)
	org := ctx.Org().Organization.AsUser()
	group, err := repo_model.CreateRepoGroup(ctx, org, form.Name, form.Description)
	if err != nil {
		projectWriteError(ctx, err)
		return
	}
	ctx.JSON(http.StatusCreated, convert.ToProject(group, org.Name))
}

// EditProject renames a project or changes its description
func EditProject(ctx *context.APIContext) {
	// swagger:operation PATCH /orgs/{org}/projects/{id} organization orgEditProject
	// ---
	// summary: Rename a project or change its description
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the project
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/EditProjectOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/Project"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"

	group := ownedProject(ctx)
	if group == nil {
		return
	}
	form := web.GetForm(ctx).(*api.EditProjectOption)
	org := ctx.Org().Organization.AsUser()
	if form.Name != nil && *form.Name != group.Name {
		if err := repo_service.RenameRepoGroup(ctx, org, group, *form.Name); err != nil {
			projectWriteError(ctx, err)
			return
		}
	}
	if form.Description != nil && *form.Description != group.Description {
		group.Description = *form.Description
		if err := repo_model.UpdateRepoGroupDescription(ctx, group); err != nil {
			ctx.Error(http.StatusInternalServerError, "UpdateRepoGroupDescription", err)
			return
		}
	}
	ctx.JSON(http.StatusOK, convert.ToProject(group, org.Name))
}

// DeleteProject deletes an empty project
func DeleteProject(ctx *context.APIContext) {
	// swagger:operation DELETE /orgs/{org}/projects/{id} organization orgDeleteProject
	// ---
	// summary: Delete a project that holds no repositories, trashed ones included
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the project
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"

	group := ownedProject(ctx)
	if group == nil {
		return
	}
	if err := repo_service.DeleteRepoGroup(ctx, ctx.Org().Organization.AsUser(), group); err != nil {
		projectWriteError(ctx, err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

// TransferProject moves a project with its repositories to another organization
func TransferProject(ctx *context.APIContext) {
	// swagger:operation POST /orgs/{org}/projects/{id}/transfer organization orgTransferProject
	// ---
	// summary: Move a project with its repositories to another organization (site admins only)
	// description: With dry_run, lists what the move would do without moving anything. Otherwise confirm must be
	//   true, and the answer lists what the move did. While the preview lists conflicts, nothing moves (409).
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the project
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/TransferProjectOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/ProjectTransferPreview"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/ProjectTransferPreview"
	//   "422":
	//     "$ref": "#/responses/validationError"

	if !ctx.Doer().IsAdmin {
		ctx.Error(http.StatusForbidden, "", "only a site administrator may move a project to another organization")
		return
	}
	group := ownedProject(ctx)
	if group == nil {
		return
	}
	form := web.GetForm(ctx).(*api.TransferProjectOption)
	newOrg, err := user_model.GetUserByName(ctx, form.NewOrg)
	if user_model.IsErrUserNotExist(err) || err == nil && !newOrg.IsOrganization() {
		ctx.Error(http.StatusUnprocessableEntity, "", "new_org is not an organization")
		return
	} else if err != nil {
		ctx.Error(http.StatusInternalServerError, "GetUserByName", err)
		return
	}
	if !form.DryRun && !form.Confirm {
		ctx.Error(http.StatusUnprocessableEntity, "", "confirm must be true to move the project")
		return
	}
	preview, err := repo_service.PreviewRepoGroupTransfer(ctx, ctx.Doer(), group, newOrg)
	if err != nil {
		projectTransferError(ctx, err)
		return
	}
	if len(preview.Conflicts) > 0 {
		ctx.JSON(http.StatusConflict, toProjectTransferPreview(preview))
		return
	}
	if form.DryRun {
		ctx.JSON(http.StatusOK, toProjectTransferPreview(preview))
		return
	}
	if _, err := repo_service.TransferRepoGroup(ctx, ctx.Doer(), group, newOrg); repo_service.IsErrGroupTransferConflict(err) {
		// something changed since the preview: list the conflicts as they are now
		if preview, err = repo_service.PreviewRepoGroupTransfer(ctx, ctx.Doer(), group, newOrg); err != nil {
			projectTransferError(ctx, err)
			return
		}
		ctx.JSON(http.StatusConflict, toProjectTransferPreview(preview))
		return
	} else if err != nil {
		projectTransferError(ctx, err)
		return
	}
	if err := repomove.Dispatch(ctx); err != nil { // the cron task starts them otherwise
		log.Error("Starting the storage moves of project %d: %v", group.ID, err)
	}
	ctx.JSON(http.StatusOK, toProjectTransferPreview(preview))
}

func projectTransferError(ctx *context.APIContext, err error) {
	switch {
	case errors.Is(err, util.ErrPermissionDenied):
		ctx.Error(http.StatusForbidden, "", err.Error())
	case organization.IsErrOrgArchived(err):
		ctx.Error(http.StatusUnprocessableEntity, "", "an archived organization's projects can't move")
	case errors.Is(err, repo_service.ErrRepoMoved):
		ctx.Error(http.StatusConflict, "", "a repository moved in or out of the project meanwhile, try again")
	case errors.Is(err, repo_model.ErrRepoGroupNotExist): // moved or deleted meanwhile
		ctx.NotFound()
	default:
		projectWriteError(ctx, err)
	}
}

func toProjectTransferPreview(p *repo_service.GroupTransferPreview) *api.ProjectTransferPreview {
	out := &api.ProjectTransferPreview{
		Project: convert.ToProject(p.Group, p.To.Name), From: p.From.Name, To: p.To.Name,
		Repositories: p.Repositories, LinkedTeams: p.LinkedTeams, RevokedTokens: p.RevokedTokens,
		DeletedRepoTokens: p.DeletedRepoTokens, RemovedCollaborators: p.RemovedCollaborators,
		OldOrgCounts: p.OldOrg, MovedCounts: p.Moved, NewShare: p.NewShare, StorageMoves: p.StorageMoves,
		BranchRules: []*api.ProjectTransferRule{}, Conflicts: []*api.ProjectTransferConflict{},
	}
	for _, r := range p.Rules {
		out.BranchRules = append(out.BranchRules, &api.ProjectTransferRule{RuleName: r.RuleName, DroppedTeams: r.DroppedTeams, DroppedUsers: r.DroppedUsers})
	}
	for _, c := range p.Conflicts {
		out.Conflicts = append(out.Conflicts, &api.ProjectTransferConflict{Kind: c.Kind, Name: c.Name})
	}
	return out
}
