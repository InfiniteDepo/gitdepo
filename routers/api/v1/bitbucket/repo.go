// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"fmt"
	"net/http"
	"strings"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/structs"
	"forgejo.org/routers/api/v1/org"
	"forgejo.org/services/context"

	"xorm.io/builder"
)

// Repository is Bitbucket's RestRepository.
type Repository struct {
	Slug          string            `json:"slug"`
	ID            int64             `json:"id"`
	Name          string            `json:"name"`
	Description   string            `json:"description,omitempty"`
	HierarchyID   string            `json:"hierarchyId"`
	ScmID         string            `json:"scmId"`
	State         string            `json:"state"`
	StatusMessage string            `json:"statusMessage"`
	Forkable      bool              `json:"forkable"`
	Project       *Project          `json:"project"`
	Public        bool              `json:"public"`
	Archived      bool              `json:"archived"`
	Links         map[string][]Link `json:"links"`
}

func toRepository(repo *repo_model.Repository, owner *user_model.User, project *Project) *Repository {
	state, message := "AVAILABLE", "Available"
	if repo.IsBeingCreated() {
		state, message = "INITIALISING", "Initialising"
	}
	hierarchy := repo.ID
	if repo.IsFork {
		hierarchy = repo.ForkID
	}
	clone := []Link{{Href: repo.CloneLink().HTTPS, Name: "http"}}
	if !setting.SSH.Disabled {
		clone = append(clone, Link{Href: repo.CloneLink().SSH, Name: "ssh"})
	}
	return &Repository{
		Slug:          repo.LowerName,
		ID:            repo.ID,
		Name:          repo.Name,
		Description:   repo.Description,
		HierarchyID:   fmt.Sprintf("%020x", hierarchy),
		ScmID:         "git",
		State:         state,
		StatusMessage: message,
		Forkable:      !setting.Repository.DisableForks,
		Project:       project,
		Public:        !repo.IsPrivate && owner.Visibility == structs.VisibleTypePublic,
		Archived:      repo.IsArchived,
		Links: map[string][]Link{
			"clone": clone,
			"self":  {{Href: repo.HTMLURL()}},
		},
	}
}

// visibleProject reports whether the request may see the project, by the native API's rule.
func visibleProject(ctx *context.APIContext, group *repo_model.RepoGroup) (bool, error) {
	return db.GetEngine(ctx).Where(org.VisibleProjectCond(ctx, group.OwnerID)).And(builder.Eq{"`repo_group`.id": group.ID}).Exist(new(repo_model.RepoGroup))
}

// findProject loads the project of `{projectKey}`; a project the request can't see answers like a missing one.
func findProject(ctx *context.APIContext) (*user_model.User, *repo_model.RepoGroup, string) {
	key := ctx.Params("projectKey")
	setNotFound(ctx.Req.Context(), exNoSuchProject, projectMissing(key))
	owner, group, err := resolveProject(ctx, key)
	if err == nil {
		var visible bool
		if visible, err = visibleProject(ctx, group); err == nil && !visible {
			err = repo_model.ErrRepoGroupNotExist
		}
	}
	if isNotFound(err) {
		ctx.NotFound()
		return nil, nil, ""
	} else if err != nil {
		serverError(ctx, "findProject", err)
		return nil, nil, ""
	}
	keys, err := repo_model.BitbucketProjectKeys(ctx, []int64{group.ID})
	if err != nil {
		serverError(ctx, "BitbucketProjectKeys", err)
		return nil, nil, ""
	}
	return owner, group, projectKey(keys, owner.Name, group)
}

// ListProjects lists the projects the request can see, by name.
func ListProjects(ctx *context.APIContext) {
	start, limit := pageParams(ctx)
	cond := org.VisibleProjectCond(ctx, 0)
	if name := ctx.FormTrim("name"); name != "" {
		cond = cond.And(builder.Like{"`repo_group`.lower_name", strings.ToLower(name)})
	}
	groups := make([]*repo_model.RepoGroup, 0, limit+1)
	if err := db.GetEngine(ctx).Where(cond).OrderBy("`repo_group`.lower_name, `repo_group`.id").Limit(limit+1, start).Find(&groups); err != nil {
		serverError(ctx, "ListProjects", err)
		return
	}
	ownerIDs := make([]int64, 0, len(groups))
	groupIDs := make([]int64, 0, len(groups))
	for _, g := range groups {
		ownerIDs = append(ownerIDs, g.OwnerID)
		groupIDs = append(groupIDs, g.ID)
	}
	users, err := user_model.GetUserByIDs(ctx, ownerIDs)
	if err != nil {
		serverError(ctx, "GetUserByIDs", err)
		return
	}
	owners := make(map[int64]*user_model.User, len(users))
	for _, u := range users {
		owners[u.ID] = u
	}
	keys, err := repo_model.BitbucketProjectKeys(ctx, groupIDs)
	if err != nil {
		serverError(ctx, "BitbucketProjectKeys", err)
		return
	}
	projects := make([]*Project, 0, len(groups))
	for _, g := range groups {
		owner, ok := owners[g.OwnerID]
		if !ok {
			continue
		}
		projects = append(projects, toProject(projectKey(keys, owner.Name, g), owner.Name, g))
	}
	ctx.JSON(http.StatusOK, newPage(projects, start, limit))
}

// GetProject answers one project.
func GetProject(ctx *context.APIContext) {
	owner, group, key := findProject(ctx)
	if group != nil {
		ctx.JSON(http.StatusOK, toProject(key, owner.Name, group))
	}
}

// ListProjectRepos lists the repositories of a project the request can see, by slug.
func ListProjectRepos(ctx *context.APIContext) {
	owner, group, key := findProject(ctx)
	if group == nil {
		return
	}
	start, limit := pageParams(ctx)
	opts := org.ProjectRepoSearchOptions(ctx, owner.ID)
	opts.GroupID = group.ID
	repos := make([]*repo_model.Repository, 0, limit+1)
	if err := db.GetEngine(ctx).Where(repo_model.SearchRepositoryCondition(opts)).
		OrderBy("`repository`.lower_name, `repository`.id").Limit(limit+1, start).Find(&repos); err != nil {
		serverError(ctx, "ListProjectRepos", err)
		return
	}
	project := toProject(key, owner.Name, group)
	values := make([]*Repository, 0, len(repos))
	for _, repo := range repos {
		repo.Owner = owner
		values = append(values, toRepository(repo, owner, project))
	}
	ctx.JSON(http.StatusOK, newPage(values, start, limit))
}

// RepoAssignment loads the repository of `{projectKey}/repos/{repositorySlug}`: first the repository imported from
// that Bitbucket path, as /scm/KEY/slug finds it, so both always name the same repository; then the repository of
// that name in the project the key names. Every miss is one 404, and the native permission check that follows
// (RepoAccess) answers it too, so a hidden repository answers like a missing one.
func RepoAssignment(ctx *context.APIContext) {
	key, slug := ctx.Params("projectKey"), ctx.Params("repositorySlug")
	setNotFound(ctx.Req.Context(), exNoSuchRepo, fmt.Sprintf("Repository %s/%s does not exist.", key, slug))

	repo, group, err := findRepository(ctx, key, slug)
	if isNotFound(err) {
		ctx.NotFound()
		return
	} else if err != nil {
		serverError(ctx, "RepoAssignment", err)
		return
	}
	getState(ctx.Req.Context()).group = group
	ctx.SetUser(repo.Owner)
	ctx.Repo().Repository = repo
	ctx.Repo().Owner = repo.Owner
}

// findRepository finds the repository of a Bitbucket path, with its owner and project, as RepoAssignment does. It
// doesn't check that the request may see it.
func findRepository(ctx *context.APIContext, key, slug string) (*repo_model.Repository, *repo_model.RepoGroup, error) {
	var owner *user_model.User
	var group *repo_model.RepoGroup
	repo, err := repo_model.GetRepositoryByBitbucketPath(ctx, key, slug)
	if err == nil {
		// an imported repository moved to the root of its organization is not reachable here; never another one
		if repo.GroupID == 0 {
			err = repo_model.ErrRepoNotExist{Name: slug}
		} else {
			group, err = repo_model.GetRepoGroupByID(ctx, repo.OwnerID, repo.GroupID)
		}
	} else if repo_model.IsErrRepoNotExist(err) {
		if owner, group, err = resolveProject(ctx, key); err == nil {
			if repo, err = repo_model.GetRepositoryByPath(ctx, owner.ID, group.Name, slug); err == nil {
				repo.Owner = owner
			}
		}
	}
	return repo, group, err
}

// GetRepository answers one repository.
func GetRepository(ctx *context.APIContext) {
	repo := ctx.Repo().Repository
	group := getState(ctx.Req.Context()).group
	keys, err := repo_model.BitbucketProjectKeys(ctx, []int64{group.ID})
	if err != nil {
		serverError(ctx, "BitbucketProjectKeys", err)
		return
	}
	project := toProject(projectKey(keys, repo.Owner.Name, group), repo.Owner.Name, group)
	ctx.JSON(http.StatusOK, toRepository(repo, repo.Owner, project))
}
