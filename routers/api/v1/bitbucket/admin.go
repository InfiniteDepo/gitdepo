// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	stdCtx "context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"forgejo.org/models"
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
	"forgejo.org/services/migrations"
	repo_service "forgejo.org/services/repository"

	"code.forgejo.org/go-chi/binding"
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
	Name          *string     `json:"name"`
	ScmID         *string     `json:"scmId"`
	Description   *string     `json:"description"`
	Public        *bool       `json:"public"`
	Archived      *bool       `json:"archived"`
	DefaultBranch *string     `json:"defaultBranch"`
	Project       *projectRef `json:"project"`
}

// projectRef is a RestProject named by its key.
type projectRef struct {
	Key string `json:"key"`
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

// DeleteProject deletes a project that holds no repositories, trashed ones included, with its grant teams.
func DeleteProject(ctx *context.APIContext) {
	if !orgWideToken(ctx) {
		return
	}
	group := getState(ctx.Req.Context()).group
	// the project's grant teams go with it: left behind, they would block grants on a project of the same name
	if err := repo_service.DeleteRepoGroupWith(ctx, ctx.Org().Organization.AsUser(), group, func(ctx stdCtx.Context) error {
		return migrations.DeleteBitbucketProjectTeams(ctx, group.OwnerID, group.ID)
	}); err != nil {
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

// validRepoFields checks a native create or edit option by its binding rules (name, description, default branch),
// else answers 400.
func validRepoFields(ctx *context.APIContext, opts any) bool {
	errs := binding.Validate(ctx.Req, opts)
	if len(errs) == 0 {
		return true
	}
	fields := map[string]string{"Name": "name", "Description": "description", "DefaultBranch": "defaultBranch"}
	names := make([]string, 0, len(errs[0].FieldNames))
	for _, f := range errs[0].FieldNames {
		if n, ok := fields[f]; ok {
			f = n
		}
		names = append(names, f)
	}
	ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("Invalid %s (%s).", strings.Join(names, ", "), errs[0].Classification))
	return false
}

// CreateRepository creates a repository in the project, for someone who may create repositories in its
// organization, as the native API's organization repository create.
func CreateRepository(ctx *context.APIContext) {
	// as the native migrate into a project: a project is organization-wide
	if !orgWideToken(ctx) {
		return
	}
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
	if !validRepoFields(ctx, &api.CreateRepoOption{Name: opts.Name, Description: opts.Description, DefaultBranch: opts.DefaultBranch}) {
		return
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
	opts := api.EditRepoOption{Description: req.Description, Archived: req.Archived}
	if req.Name != nil && *req.Name != r.Name {
		name := strings.TrimSpace(*req.Name)
		opts.Name = &name
	}
	if req.Public != nil {
		private := !*req.Public
		opts.Private = &private
	}
	if !validRepoFields(ctx, &opts) {
		return
	}
	target, ok := moveTarget(ctx, req.Project, opts.Name)
	if !ok || !repo.ApplyEdit(ctx, opts) {
		return
	}
	if target != nil {
		if ctx.Repo().GitRepo != nil {
			ctx.Repo().GitRepo.Close()
			ctx.Repo().GitRepo = nil
		}
		if err := repo_service.MoveRepository(ctx, ctx.Doer(), r, target.ID); err != nil {
			moveError(ctx, err)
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

// moveTarget resolves the project an update moves the repository to: nil when project.key is absent or names the
// repository's own project. Before the edit applies anything it checks what the move would refuse: an organization
// owner's move (checked before the project is looked up, so a hidden project and a missing one look the same), a
// project of the repository's organization (else 404), a repository ready to move, and its name (newName if the
// edit renames it) free in the target (409). On ok false it has answered.
func moveTarget(ctx *context.APIContext, project *projectRef, newName *string) (*repo_model.RepoGroup, bool) {
	if project == nil || strings.TrimSpace(project.Key) == "" {
		return nil, true
	}
	key := strings.TrimSpace(project.Key)
	current := stateProject(ctx)
	if current == nil {
		return nil, false
	} else if strings.EqualFold(key, current.Key) { // the repository sent back as read
		return nil, true
	}
	r := ctx.Repo().Repository
	if !orgWideToken(ctx) {
		return nil, false
	}
	if !ctx.IsUserSiteAdmin() {
		if isOwner, err := organization.OrgFromUser(ctx.Repo().Owner).IsActingOwner(ctx, ctx.Doer()); err != nil {
			serverError(ctx, "IsActingOwner", err)
			return nil, false
		} else if !isOwner {
			ctx.Error(http.StatusForbidden, "", "Only an organization owner may move a repository to another project.")
			return nil, false
		}
	}
	owner, group, err := resolveProject(ctx, key)
	if isNotFound(err) || (err == nil && owner.ID != r.OwnerID) {
		writeNotFound(ctx, exNoSuchProject, projectMissing(key))
		return nil, false
	} else if err != nil {
		serverError(ctx, "resolveProject", err)
		return nil, false
	}
	if group.ID == r.GroupID {
		return nil, true
	}
	if err := models.TestRepositoryReadyForTransfer(r.Status); err != nil {
		ctx.Error(http.StatusConflict, "", "The repository is being migrated or transferred.")
		return nil, false
	}
	name := r.Name
	if newName != nil {
		name = *newName
	}
	// as MoveRepository: a repository of that name, or a redirect to another repository (TakeRedirectPath)
	taken, err := repo_model.IsRepositoryModelExistInGroup(ctx, r.OwnerID, group.ID, name)
	if err == nil && !taken {
		taken, err = db.GetEngine(ctx).Where("owner_id = ? AND group_id = ? AND lower_name = ? AND redirect_repo_id <> ?",
			r.OwnerID, group.ID, strings.ToLower(name), r.ID).Exist(new(repo_model.Redirect))
	}
	if err != nil {
		serverError(ctx, "IsRepositoryModelExistInGroup", err)
		return nil, false
	} else if taken {
		moveError(ctx, repo_model.ErrRepoAlreadyExist{Uname: r.OwnerName, Name: name})
		return nil, false
	}
	return group, true
}

func moveError(ctx *context.APIContext, err error) {
	switch {
	case errors.Is(err, util.ErrPermissionDenied):
		ctx.Error(http.StatusForbidden, "", "Only an organization owner may move a repository to another project.")
	case repo_model.IsErrRepoAlreadyExist(err), repo_model.IsErrRepoFilesAlreadyExist(err), errors.Is(err, util.ErrAlreadyExist):
		ctx.Error(http.StatusConflict, "", "A repository with the same name already exists in the target project.")
	case models.IsErrRepoTransferInProgress(err):
		ctx.Error(http.StatusConflict, "", "The repository is being migrated or transferred.")
	case errors.Is(err, repo_model.ErrRepoGroupNotExist):
		writeNotFound(ctx, exNoSuchProject, "The target project does not exist.")
	case errors.Is(err, repo_service.ErrRepoMoved), errors.Is(err, util.ErrInvalidArgument), organization.IsErrOrgArchived(err):
		ctx.Error(http.StatusConflict, "", err.Error())
	default:
		serverError(ctx, "MoveRepository", err)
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
