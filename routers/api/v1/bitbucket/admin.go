// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	access_model "forgejo.org/models/perm/access"
	quota_model "forgejo.org/models/quota"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/optional"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/routers/api/v1/org"
	"forgejo.org/routers/api/v1/repo"
	"forgejo.org/routers/api/v1/utils"
	"forgejo.org/services/context"
	repo_service "forgejo.org/services/repository"

	"xorm.io/builder"
)

// projectRequest is the part of RestProject a write reads.
type projectRequest struct {
	Key         *string `json:"key"`
	Name        *string `json:"name"`
	Description *string `json:"description"`
}

// repositoryRequest is the part of RestRepository a write reads.
type repositoryRequest struct {
	Name          *string `json:"name"`
	ScmID         *string `json:"scmId"`
	Description   *string `json:"description"`
	Public        *bool   `json:"public"`
	Archived      *bool   `json:"archived"`
	DefaultBranch *string `json:"defaultBranch"`
	Project       *struct {
		Key string `json:"key"`
	} `json:"project"`
}

// setOrg makes the organization the request's, for the native organization checks (reqOrgOwnership, quotas) that
// follow, and refuses a write to an archived organization as orgAssignment does.
func setOrg(ctx *context.APIContext, owner *user_model.User) bool {
	ctx.SetOrg(&context.APIOrganization{Organization: organization.OrgFromUser(owner)})
	ctx.SetUser(owner)
	if context.IsArchivedOrgWrite(ctx.Req, owner, context.ArchivedOrgOpenRoutes...) {
		ctx.Error(http.StatusForbidden, "", "The organization is archived and read-only.")
		return false
	}
	return true
}

// ProjectAssignment loads the project of `{projectKey}` the request can see (a hidden one answers like a missing
// one) and makes its organization the request's.
func ProjectAssignment(ctx *context.APIContext) {
	owner, group, key := findProject(ctx)
	if group == nil || !setOrg(ctx, owner) {
		return
	}
	st := getState(ctx.Req.Context())
	st.group, st.key = group, key
}

// ProjectCreateAssignment reads a project create request and makes the organization its key names (ORG~PROJECT) the
// request's. An organization the request can't see answers like a missing one.
func ProjectCreateAssignment(ctx *context.APIContext) {
	var req projectRequest
	if !readJSON(ctx, &req) {
		return
	}
	key := ""
	if req.Key != nil {
		key = strings.TrimSpace(*req.Key)
	}
	orgName, groupName, ok := strings.Cut(key, "~")
	if !ok || orgName == "" || groupName == "" {
		ctx.Error(http.StatusBadRequest, "", "The project key must be ORGANIZATION~PROJECT: gitdepo projects belong to an organization.")
		return
	}
	if req.Name == nil || *req.Name == "" {
		req.Name = &groupName
	} else if !strings.EqualFold(*req.Name, groupName) {
		ctx.Error(http.StatusBadRequest, "", "The project name must be the part of the key after '~' (in any case).")
		return
	}
	owner, err := user_model.GetUserByName(ctx, orgName)
	if user_model.IsErrUserNotExist(err) || (err == nil && (!owner.IsOrganization() || !organization.HasOrgOrUserVisible(ctx, owner, ctx.Doer()))) {
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("Organization %s does not exist.", orgName))
		return
	} else if err != nil {
		serverError(ctx, "GetUserByName", err)
		return
	}
	if setOrg(ctx, owner) {
		getState(ctx.Req.Context()).project = &req
	}
}

// orgWideToken refuses a token limited to public or specific repositories for an organization-wide write, as the
// native project endpoints do.
func orgWideToken(ctx *context.APIContext) bool {
	if !utils.IsOrgWideToken(ctx) {
		ctx.Error(http.StatusForbidden, "", "The token must not be limited to public or specific repositories.")
		return false
	}
	return true
}

func projectWriteError(ctx *context.APIContext, err error) {
	switch {
	case repo_model.IsErrRepoAlreadyExist(err), repo_model.IsErrRepoFilesAlreadyExist(err):
		ctx.Error(http.StatusConflict, "", "The project name is already in use.")
	case errors.Is(err, repo_model.ErrRepoGroupNotEmpty):
		ctx.Error(http.StatusConflict, "", "The project can not be deleted as it contains repositories.")
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusBadRequest, "", err.Error())
	case errors.Is(err, util.ErrPermissionDenied):
		ctx.Error(http.StatusForbidden, "", "You may not change this project.")
	default:
		serverError(ctx, "project", err)
	}
}

// CreateProject creates a project in the organization of its key (ProjectCreateAssignment), for an organization
// owner (reqOrgOwnership).
func CreateProject(ctx *context.APIContext) {
	if !orgWideToken(ctx) {
		return
	}
	req := getState(ctx.Req.Context()).project
	owner := ctx.Org().Organization.AsUser()
	description := ""
	if req.Description != nil {
		description = *req.Description
	}
	group, err := repo_model.CreateRepoGroup(ctx, owner, *req.Name, description)
	if err != nil {
		projectWriteError(ctx, err)
		return
	}
	ctx.JSON(http.StatusCreated, toProject(projectKey(nil, owner.Name, group), owner.Name, group))
}

// UpdateProject renames a project or changes its description. Its key follows its name unless it was imported with
// one; a key in the request must be the one the project has afterwards. 201 says the key changed.
func UpdateProject(ctx *context.APIContext) {
	if !orgWideToken(ctx) {
		return
	}
	var req projectRequest
	if !readJSON(ctx, &req) {
		return
	}
	st := getState(ctx.Req.Context())
	group, oldKey := st.group, st.key
	owner := ctx.Org().Organization.AsUser()
	keys, err := repo_model.BitbucketProjectKeys(ctx, []int64{group.ID})
	if err != nil {
		serverError(ctx, "BitbucketProjectKeys", err)
		return
	}
	name := group.Name
	if req.Name != nil && *req.Name != "" {
		name = *req.Name
	}
	newKey := projectKey(keys, owner.Name, &repo_model.RepoGroup{ID: group.ID, Name: name})
	if req.Key != nil && !strings.EqualFold(strings.TrimSpace(*req.Key), newKey) {
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("The project key would be %s: it follows the project name.", newKey))
		return
	}
	if name != group.Name {
		if err := repo_service.RenameRepoGroup(ctx, owner, group, name); err != nil {
			projectWriteError(ctx, err)
			return
		}
	}
	if req.Description != nil && *req.Description != group.Description {
		group.Description = *req.Description
		if err := repo_model.UpdateRepoGroupDescription(ctx, group); err != nil {
			serverError(ctx, "UpdateRepoGroupDescription", err)
			return
		}
	}
	status := http.StatusOK
	if newKey != oldKey {
		status = http.StatusCreated
	}
	ctx.JSON(status, toProject(newKey, owner.Name, group))
}

// DeleteProject deletes a project that holds no repositories, trashed ones included.
func DeleteProject(ctx *context.APIContext) {
	if !orgWideToken(ctx) {
		return
	}
	if err := repo_service.DeleteRepoGroup(ctx, ctx.Org().Organization.AsUser(), getState(ctx.Req.Context()).group); err != nil {
		projectWriteError(ctx, err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

// stateProject is the Bitbucket project of the request's project (ProjectAssignment or RepoAssignment).
func stateProject(ctx *context.APIContext) *Project {
	st := getState(ctx.Req.Context())
	owner := ctx.User()
	if st.key == "" {
		keys, err := repo_model.BitbucketProjectKeys(ctx, []int64{st.group.ID})
		if err != nil {
			serverError(ctx, "BitbucketProjectKeys", err)
			return nil
		}
		st.key = projectKey(keys, owner.Name, st.group)
	}
	return toProject(st.key, owner.Name, st.group)
}

// CreateRepository creates a repository in the project, for someone who may create repositories in its
// organization, as the native API's organization repository create.
func CreateRepository(ctx *context.APIContext) {
	var req repositoryRequest
	if !readJSON(ctx, &req) {
		return
	}
	if req.Name == nil || strings.TrimSpace(*req.Name) == "" {
		ctx.Error(http.StatusBadRequest, "", "A repository name is required.")
		return
	}
	if req.ScmID != nil && *req.ScmID != "" && *req.ScmID != "git" {
		ctx.Error(http.StatusBadRequest, "", "Only git repositories are supported.")
		return
	}
	owner := ctx.User()
	if !ctx.IsUserSiteAdmin() {
		if ok, err := ctx.Org().Organization.CanCreateOrgRepo(ctx, ctx.Doer().ID); err != nil {
			serverError(ctx, "CanCreateOrgRepo", err)
			return
		} else if !ok {
			ctx.Error(http.StatusForbidden, "", "You may not create repositories in this organization.")
			return
		}
	}
	opts := repo_service.CreateRepoOptions{
		Name:      strings.TrimSpace(*req.Name),
		GroupID:   getState(ctx.Req.Context()).group.ID,
		IsPrivate: setting.Repository.ForcePrivate || req.Public == nil || !*req.Public,
	}
	if req.Description != nil {
		opts.Description = *req.Description
	}
	if req.DefaultBranch != nil {
		opts.DefaultBranch = branchName(*req.DefaultBranch)
	}
	r, err := repo_service.CreateRepository(ctx, ctx.Doer(), owner, opts)
	if err != nil {
		switch {
		case repo_model.IsErrRepoAlreadyExist(err), repo_model.IsErrRepoFilesAlreadyExist(err):
			ctx.Error(http.StatusConflict, "", "A repository with the same name already exists.")
		case errors.As(err, &quota_model.ErrPersonalRepoLimit{}):
			ctx.Error(http.StatusRequestEntityTooLarge, "", err.Error())
		case organization.IsErrOrgArchived(err), errors.As(err, &repo_module.ErrPersonalRepoPolicy{}):
			ctx.Error(http.StatusForbidden, "", err.Error())
		case db.IsErrNameReserved(err), db.IsErrNamePatternNotAllowed(err), db.IsErrNameCharsNotAllowed(err),
			errors.Is(err, util.ErrInvalidArgument):
			ctx.Error(http.StatusBadRequest, "", err.Error())
		default:
			serverError(ctx, "CreateRepository", err)
		}
		return
	}
	if r, err = repo_model.GetRepositoryByID(ctx, r.ID); err != nil {
		serverError(ctx, "GetRepositoryByID", err)
		return
	}
	project := stateProject(ctx)
	if project != nil {
		ctx.JSON(http.StatusCreated, toRepository(r, owner, project))
	}
}

// UpdateRepository changes a repository's name, description, visibility or archived state through the native
// repository edit (its checks and policies included), and moves it to another project of its organization when
// project.key names one (an organization owner's move, as on the web).
func UpdateRepository(ctx *context.APIContext) {
	var req repositoryRequest
	if !readJSON(ctx, &req) {
		return
	}
	r := ctx.Repo().Repository
	var target *repo_model.RepoGroup
	if req.Project != nil && req.Project.Key != "" && !strings.EqualFold(req.Project.Key, stateProject(ctx).Key) {
		owner, group, err := resolveProject(ctx, strings.TrimSpace(req.Project.Key))
		if isNotFound(err) || (err == nil && owner.ID != r.OwnerID) {
			ctx.Error(http.StatusBadRequest, "", "The target project must be a project of the repository's organization.")
			return
		} else if err != nil {
			serverError(ctx, "resolveProject", err)
			return
		}
		if !orgWideToken(ctx) {
			return
		}
		// refuse before the edit applies anything; MoveRepository checks again
		if !ctx.IsUserSiteAdmin() {
			if isOwner, err := organization.OrgFromUser(owner).IsActingOwner(ctx, ctx.Doer()); err != nil {
				serverError(ctx, "IsActingOwner", err)
				return
			} else if !isOwner {
				ctx.Error(http.StatusForbidden, "", "Only an organization owner may move a repository to another project.")
				return
			}
		}
		target = group
	}
	if ctx.Written() {
		return
	}
	opts := api.EditRepoOption{Description: req.Description, Archived: req.Archived}
	if req.Name != nil && *req.Name != r.Name {
		name := strings.TrimSpace(*req.Name)
		opts.Name = &name
	}
	if req.Public != nil {
		private := !*req.Public
		opts.Private = &private
	}
	if !repo.ApplyEdit(ctx, opts) {
		return
	}
	if target != nil {
		if err := repo_service.MoveRepository(ctx, ctx.Doer(), r, target.ID); err != nil {
			switch {
			case errors.Is(err, util.ErrPermissionDenied):
				ctx.Error(http.StatusForbidden, "", "Only an organization owner may move a repository to another project.")
			case repo_model.IsErrRepoAlreadyExist(err), repo_model.IsErrRepoFilesAlreadyExist(err), errors.Is(err, util.ErrAlreadyExist):
				ctx.Error(http.StatusConflict, "", "A repository with the same name already exists in the target project.")
			case errors.Is(err, util.ErrInvalidArgument), organization.IsErrOrgArchived(err):
				ctx.Error(http.StatusConflict, "", err.Error())
			default:
				serverError(ctx, "MoveRepository", err)
			}
			return
		}
		st := getState(ctx.Req.Context())
		st.group, st.key = target, ""
	}
	updated, err := repo_model.GetRepositoryByID(ctx, r.ID)
	if err != nil {
		serverError(ctx, "GetRepositoryByID", err)
		return
	}
	if project := stateProject(ctx); project != nil {
		ctx.JSON(http.StatusCreated, toRepository(updated, ctx.Repo().Owner, project))
	}
}

// DeleteRepository deletes a repository (into the trash) by the native rules: the owner, an organization owner or a
// site admin. Bitbucket answers 202, the deletion being scheduled.
func DeleteRepository(ctx *context.APIContext) {
	r := ctx.Repo().Repository
	if ok, err := repo_module.CanUserDelete(ctx, r, ctx.Doer()); err != nil {
		serverError(ctx, "CanUserDelete", err)
		return
	} else if !ok {
		ctx.Error(http.StatusForbidden, "", "Only an organization owner may delete this repository.")
		return
	}
	if ctx.Repo().GitRepo != nil {
		ctx.Repo().GitRepo.Close()
	}
	if err := repo_service.DeleteRepository(ctx, ctx.Doer(), r, true); err != nil {
		serverError(ctx, "DeleteRepository", err)
		return
	}
	ctx.Status(http.StatusAccepted)
}

// SearchRepositories lists the repositories in projects the request can read, by slug, filtered by name and
// project name (case-insensitive substrings), project key, visibility, archived (ACTIVE by default), state and
// permission. With a permission, each repository of the page is checked, so a page may hold fewer than limit values
// (follow nextPageStart) and limit is at most 100.
func SearchRepositories(ctx *context.APIContext) {
	permission := strings.ToUpper(ctx.FormTrim("permission"))
	maxPage := maxLimit
	switch permission {
	case "":
	case "REPO_READ", "REPO_WRITE", "REPO_ADMIN":
		maxPage = 100
	default:
		ctx.Error(http.StatusBadRequest, "", "permission must be REPO_READ, REPO_WRITE or REPO_ADMIN.")
		return
	}
	start, limit := pageParamsWith(ctx, defaultLimit, maxPage)
	opts := org.ProjectRepoSearchOptions(ctx, 0)
	cond := builder.Neq{"`repository`.group_id": 0}
	var conds []builder.Cond
	switch strings.ToLower(ctx.FormTrim("visibility")) {
	case "":
	case "public":
		opts.IsPrivate = optional.Some(false)
	case "private":
		opts.IsPrivate = optional.Some(true)
	default:
		ctx.Error(http.StatusBadRequest, "", "visibility must be public or private.")
		return
	}
	switch strings.ToUpper(ctx.FormTrim("archived")) {
	case "", "ACTIVE":
		opts.Archived = optional.Some(false)
	case "ARCHIVED":
		opts.Archived = optional.Some(true)
	case "ALL":
	default:
		ctx.Error(http.StatusBadRequest, "", "archived must be ACTIVE, ARCHIVED or ALL.")
		return
	}
	switch strings.ToUpper(ctx.FormTrim("state")) {
	case "":
	case "AVAILABLE":
		conds = append(conds, builder.Neq{"`repository`.status": repo_model.RepositoryBeingMigrated})
	case "INITIALISING":
		conds = append(conds, builder.Eq{"`repository`.status": repo_model.RepositoryBeingMigrated})
	case "INITIALISATION_FAILED":
		conds = append(conds, builder.Expr("1 = 0"))
	default:
		ctx.Error(http.StatusBadRequest, "", "state must be AVAILABLE, INITIALISING or INITIALISATION_FAILED.")
		return
	}
	if name := strings.ToLower(ctx.FormTrim("name")); name != "" {
		conds = append(conds, builder.Like{"`repository`.lower_name", name})
	}
	if name := strings.ToLower(ctx.FormTrim("projectname")); name != "" {
		conds = append(conds, builder.Expr("LOWER(`repository`.group_name) LIKE ?", "%"+name+"%"))
	}
	if key := ctx.FormTrim("projectkey"); key != "" {
		owner, group, err := resolveProject(ctx, key)
		if isNotFound(err) {
			ctx.JSON(http.StatusOK, newPage([]*Repository{}, start, limit))
			return
		} else if err != nil {
			serverError(ctx, "resolveProject", err)
			return
		}
		opts.OwnerID, opts.GroupID = owner.ID, group.ID
	}
	if permission != "" && !ctx.IsSigned() {
		// only signed-in users hold explicit permissions
		ctx.JSON(http.StatusOK, newPage([]*Repository{}, start, limit))
		return
	}

	repos := make([]*repo_model.Repository, 0, limit+1)
	if err := db.GetEngine(ctx).Where(builder.And(append(conds, cond, repo_model.SearchRepositoryCondition(opts))...)).
		OrderBy("`repository`.lower_name, `repository`.id").Limit(limit+1, start).Find(&repos); err != nil {
		serverError(ctx, "SearchRepositories", err)
		return
	}
	last := len(repos) <= limit
	if !last {
		repos = repos[:limit]
	}
	values, err := toRepositories(ctx, repos, permission)
	if err != nil {
		serverError(ctx, "toRepositories", err)
		return
	}
	page := newPage(values, start, limit)
	if !last {
		next := start + limit
		page.IsLastPage, page.NextPageStart = false, &next
	}
	ctx.JSON(http.StatusOK, page)
}

// toRepositories converts repositories in projects with a few queries in all, keeping those the request holds the
// permission on (REPO_READ, REPO_WRITE or REPO_ADMIN; "" keeps all).
func toRepositories(ctx *context.APIContext, repos []*repo_model.Repository, permission string) ([]*Repository, error) {
	ownerIDs := make([]int64, 0, len(repos))
	groupIDs := make([]int64, 0, len(repos))
	for _, r := range repos {
		ownerIDs = append(ownerIDs, r.OwnerID)
		groupIDs = append(groupIDs, r.GroupID)
	}
	users, err := user_model.GetUserByIDs(ctx, ownerIDs)
	if err != nil {
		return nil, err
	}
	owners := make(map[int64]*user_model.User, len(users))
	for _, u := range users {
		owners[u.ID] = u
	}
	groups := make(map[int64]*repo_model.RepoGroup, len(groupIDs))
	if err := db.GetEngine(ctx).In("id", groupIDs).Find(&groups); err != nil {
		return nil, err
	}
	keys, err := repo_model.BitbucketProjectKeys(ctx, groupIDs)
	if err != nil {
		return nil, err
	}
	values := make([]*Repository, 0, len(repos))
	for _, r := range repos {
		owner, group := owners[r.OwnerID], groups[r.GroupID]
		if owner == nil || group == nil {
			continue
		}
		r.Owner = owner
		if permission != "" {
			p, err := access_model.GetUserRepoPermissionWithReducer(ctx, r, ctx.Doer(), ctx.Reducer())
			if err != nil {
				return nil, err
			}
			switch {
			case permission == "REPO_ADMIN" && !p.IsAdmin(),
				permission == "REPO_WRITE" && !p.CanWrite(unit.TypeCode),
				!p.CanRead(unit.TypeCode):
				continue
			}
		}
		values = append(values, toRepository(r, owner, toProject(projectKey(keys, owner.Name, group), owner.Name, group)))
	}
	return values, nil
}
