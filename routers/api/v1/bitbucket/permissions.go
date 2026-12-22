// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"forgejo.org/models"
	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/util"
	"forgejo.org/services/context"
	"forgejo.org/services/migrations"
	org_service "forgejo.org/services/org"
	"forgejo.org/services/usergroup"

	"code.forgejo.org/xorm/xorm"
	"xorm.io/builder"
)

// User is Bitbucket's RestApplicationUser.
type User struct {
	Name         string `json:"name"`
	EmailAddress string `json:"emailAddress,omitempty"`
	Active       bool   `json:"active"`
	DisplayName  string `json:"displayName"`
	ID           int64  `json:"id"`
	Slug         string `json:"slug"`
	Type         string `json:"type"`
}

// PermittedUser is Bitbucket's RestPermittedUser.
type PermittedUser struct {
	User       *User  `json:"user"`
	Permission string `json:"permission"`
}

// Group is Bitbucket's group as RestPermittedGroup holds it.
type Group struct {
	Name string `json:"name"`
}

// PermittedGroup is Bitbucket's RestPermittedGroup.
type PermittedGroup struct {
	Group      Group  `json:"group"`
	Permission string `json:"permission"`
}

// the access modes a Bitbucket grant is stored at (BitbucketAccess maps admin to write)
var grantModes = []perm.AccessMode{perm.AccessModeRead, perm.AccessModeWrite}

func toUser(ctx *context.APIContext, u *user_model.User) *User {
	out := &User{Name: u.Name, Active: u.IsActive, DisplayName: u.DisplayName(), ID: u.ID, Slug: u.LowerName, Type: "NORMAL"}
	// the native API's rule for a signed-in reader
	if doer := ctx.Doer(); !u.KeepEmailPrivate || doer.ID == u.ID || doer.IsAdmin {
		out.EmailAddress = u.Email
	}
	return out
}

// permissionName is the Bitbucket permission of an access mode, on a project or a repository.
func permissionName(mode perm.AccessMode, project bool) string {
	level := "READ"
	switch {
	case mode >= perm.AccessModeAdmin:
		level = "ADMIN"
	case mode >= perm.AccessModeWrite:
		level = "WRITE"
	}
	if project {
		return "PROJECT_" + level
	}
	return "REPO_" + level
}

// grantRow is a user or user group with the highest access mode of its grants.
type grantRow struct {
	ID   int64
	Mode perm.AccessMode
}

// listGrants answers a page of the users (or user groups) a query finds, with their highest grant. sess selects
// `id` and `mode` and orders by name.
func listGrants(ctx *context.APIContext, sess *xorm.Session, groups, project bool) {
	start, limit := pageParams(ctx)
	rows := make([]*grantRow, 0, limit+1)
	if err := sess.Limit(limit+1, start).Find(&rows); err != nil {
		serverError(ctx, "listGrants", err)
		return
	}
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	if groups {
		found := make(map[int64]*organization.UserGroup, len(ids))
		if err := db.GetEngine(ctx).In("id", ids).Find(&found); err != nil {
			serverError(ctx, "UserGroups", err)
			return
		}
		values := make([]*PermittedGroup, 0, len(rows))
		for _, r := range rows {
			if g, ok := found[r.ID]; ok {
				values = append(values, &PermittedGroup{Group: Group{Name: g.Name}, Permission: permissionName(r.Mode, project)})
			}
		}
		ctx.JSON(http.StatusOK, newPage(values, start, limit))
		return
	}
	users, err := user_model.GetUserByIDs(ctx, ids)
	if err != nil {
		serverError(ctx, "GetUserByIDs", err)
		return
	}
	found := make(map[int64]*user_model.User, len(users))
	for _, u := range users {
		found[u.ID] = u
	}
	values := make([]*PermittedUser, 0, len(rows))
	for _, r := range rows {
		if u, ok := found[r.ID]; ok {
			values = append(values, &PermittedUser{User: toUser(ctx, u), Permission: permissionName(r.Mode, project)})
		}
	}
	ctx.JSON(http.StatusOK, newPage(values, start, limit))
}

// nameFilter narrows a grant list by the `filter` parameter (a case-insensitive substring of the name).
func nameFilter(ctx *context.APIContext, col string) builder.Cond {
	if filter := strings.ToLower(ctx.FormTrim("filter")); filter != "" {
		return builder.Like{col, filter}
	}
	return builder.NewCond()
}

// ListProjectUserPermissions lists the users holding a grant on the project: members of a team linked to it, at
// the team's access mode.
func ListProjectUserPermissions(ctx *context.APIContext) {
	listGrants(ctx, db.GetEngine(ctx).Table("team_user").Select("team_user.uid AS id, MAX(team.authorize) AS mode").
		Join("INNER", "team_group", "team_group.team_id = team_user.team_id").
		Join("INNER", "team", "team.id = team_user.team_id").
		Join("INNER", "`user`", "`user`.id = team_user.uid").
		Where(builder.Eq{"team_group.group_id": getState(ctx.Req.Context()).group.ID}.And(nameFilter(ctx, "`user`.lower_name"))).
		GroupBy("team_user.uid, `user`.lower_name").OrderBy("`user`.lower_name"), false, true)
}

// ListProjectGroupPermissions lists the user groups linked to a team linked to the project, at the team's mode.
func ListProjectGroupPermissions(ctx *context.APIContext) {
	listGrants(ctx, db.GetEngine(ctx).Table("user_group_team").Select("user_group.id AS id, MAX(team.authorize) AS mode").
		Join("INNER", "team_group", "team_group.team_id = user_group_team.team_id").
		Join("INNER", "team", "team.id = user_group_team.team_id").
		Join("INNER", "user_group", "user_group.id = user_group_team.group_id").
		Where(builder.Eq{"team_group.group_id": getState(ctx.Req.Context()).group.ID}.And(nameFilter(ctx, "user_group.lower_name"))).
		GroupBy("user_group.id, user_group.lower_name").OrderBy("user_group.lower_name"), true, true)
}

// ListRepoUserPermissions lists the collaborators of the repository at their mode.
func ListRepoUserPermissions(ctx *context.APIContext) {
	listGrants(ctx, db.GetEngine(ctx).Table("collaboration").Select("collaboration.user_id AS id, collaboration.mode AS mode").
		Join("INNER", "`user`", "`user`.id = collaboration.user_id").
		Where(builder.Eq{"collaboration.repo_id": ctx.Repo().Repository.ID}.And(nameFilter(ctx, "`user`.lower_name"))).
		OrderBy("`user`.lower_name"), false, false)
}

// ListRepoGroupPermissions lists the user groups linked to a team holding the repository itself (not through a
// project), at the team's mode.
func ListRepoGroupPermissions(ctx *context.APIContext) {
	listGrants(ctx, db.GetEngine(ctx).Table("user_group_team").Select("user_group.id AS id, MAX(team.authorize) AS mode").
		Join("INNER", "team_repo", "team_repo.team_id = user_group_team.team_id").
		Join("INNER", "team", "team.id = user_group_team.team_id").
		Join("INNER", "user_group", "user_group.id = user_group_team.group_id").
		Where(builder.Eq{"team_repo.repo_id": ctx.Repo().Repository.ID, "team_repo.via_group": false}.And(nameFilter(ctx, "user_group.lower_name"))).
		GroupBy("user_group.id, user_group.lower_name").OrderBy("user_group.lower_name"), true, false)
}

// grantRequest reads `name` (one or more) and, for a grant, `permission` (PROJECT_* on a project, REPO_* on a
// repository); on ok false it has answered.
func grantRequest(ctx *context.APIContext, project, grant bool) (names []string, mode perm.AccessMode, ok bool) {
	for _, n := range ctx.FormStrings("name") {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 || len(names) > 100 {
		ctx.Error(http.StatusBadRequest, "", "Name one to 100 users or groups.")
		return nil, 0, false
	}
	if !grant {
		return names, 0, true
	}
	permission := strings.ToUpper(ctx.FormTrim("permission"))
	if strings.HasPrefix(permission, "PROJECT_") == project {
		mode = migrations.BitbucketAccess(permission)
	}
	if mode == perm.AccessModeNone {
		if project {
			ctx.Error(http.StatusBadRequest, "", "permission must be PROJECT_READ, PROJECT_WRITE or PROJECT_ADMIN.")
		} else {
			ctx.Error(http.StatusBadRequest, "", "permission must be REPO_READ, REPO_WRITE or REPO_ADMIN.")
		}
		return nil, 0, false
	}
	return names, mode, true
}

// grantUsers loads the named users: active individuals, else 404.
func grantUsers(ctx *context.APIContext, names []string) ([]*user_model.User, bool) {
	users := make([]*user_model.User, 0, len(names))
	for _, name := range names {
		u, err := user_model.GetUserByName(ctx, name)
		if user_model.IsErrUserNotExist(err) || (err == nil && (!u.IsIndividual() || !u.IsActive)) {
			writeNotFound(ctx, exNoSuchUser, fmt.Sprintf("No such user '%s'.", name))
			return nil, false
		} else if err != nil {
			serverError(ctx, "GetUserByName", err)
			return nil, false
		}
		users = append(users, u)
	}
	return users, true
}

// grantGroups loads the named user groups, else 404.
func grantGroups(ctx *context.APIContext, names []string) ([]*organization.UserGroup, bool) {
	groups := make([]*organization.UserGroup, 0, len(names))
	for _, name := range names {
		g, err := organization.GetUserGroupByName(ctx, name)
		if organization.IsErrUserGroupNotExist(err) {
			writeNotFound(ctx, exNoSuchGroup, fmt.Sprintf("No such group '%s'.", name))
			return nil, false
		} else if err != nil {
			serverError(ctx, "GetUserGroupByName", err)
			return nil, false
		}
		groups = append(groups, g)
	}
	return groups, true
}

// grantTeams returns the teams of the project's (repo nil) or repository's grants for each mode, creating the one
// of `create` (AccessModeNone: none); a mode without a team is missing.
func grantTeams(ctx *context.APIContext, repo *repo_model.Repository, create perm.AccessMode) (map[perm.AccessMode]*organization.Team, bool) {
	teams := make(map[perm.AccessMode]*organization.Team, len(grantModes))
	for _, mode := range grantModes {
		team, err := migrations.BitbucketTeam(ctx, ctx.Doer(), ctx.Org().Organization, getState(ctx.Req.Context()).group, repo, mode, mode == create)
		if organization.IsErrTeamNotExist(err) {
			continue
		} else if errors.Is(err, migrations.ErrBitbucketTeamTaken) {
			ctx.Error(http.StatusConflict, "", fmt.Sprintf("Team %s exists with other access: it is never used for Bitbucket permissions.",
				migrations.BitbucketTeamName(getState(ctx.Req.Context()).group, repo, mode)))
			return nil, false
		} else if err != nil {
			grantError(ctx, err)
			return nil, false
		}
		teams[mode] = team
	}
	return teams, true
}

func grantError(ctx *context.APIContext, err error) {
	switch {
	case organization.IsErrUserNoVerifiedDomainEmail(err), errors.Is(err, util.ErrPermissionDenied), errors.Is(err, user_model.ErrBlockedByUser),
		organization.IsErrOrgArchived(err):
		ctx.Error(http.StatusForbidden, "", err.Error())
	default:
		serverError(ctx, "grant", err)
	}
}

// setUserTeams makes the users members of the team of mode (create != None) and takes their direct membership of
// the other grant teams away; a membership through a user group is the group's grant and stays.
func setUserTeams(ctx *context.APIContext, teams map[perm.AccessMode]*organization.Team, users []*user_model.User, create perm.AccessMode) {
	for _, u := range users {
		if team := teams[create]; team != nil {
			member, err := organization.IsTeamMember(ctx, team.OrgID, team.ID, u.ID)
			if err != nil {
				serverError(ctx, "IsTeamMember", err)
				return
			}
			if !member {
				// as the native team member API: an invitation where the instance adds members by invitation
				if err := org_service.InviteOrAddTeamMember(ctx, ctx.Doer(), u, team); err != nil && !organization.IsErrTeamInviteAlreadyExist(err) {
					grantError(ctx, err)
					return
				}
			}
		}
		for mode, team := range teams {
			if team == nil || mode == create {
				continue
			}
			member, err := organization.IsTeamMember(ctx, team.OrgID, team.ID, u.ID)
			if err != nil {
				serverError(ctx, "IsTeamMember", err)
				return
			}
			viaGroup, err := organization.IsTeamMemberViaUserGroup(ctx, team.ID, u.ID)
			if err != nil {
				serverError(ctx, "IsTeamMemberViaUserGroup", err)
				return
			}
			if member && !viaGroup {
				if err := models.RemoveTeamMember(ctx, team, u.ID); err != nil {
					grantError(ctx, err)
					return
				}
			}
		}
	}
	ctx.Status(http.StatusNoContent)
}

// setGroupTeams links the user groups to the team of mode (create != None) and unlinks them from the other grant
// teams.
func setGroupTeams(ctx *context.APIContext, teams map[perm.AccessMode]*organization.Team, groups []*organization.UserGroup, create perm.AccessMode) {
	for _, g := range groups {
		for mode, team := range teams {
			if team == nil {
				continue
			}
			var err error
			if mode == create {
				if err = usergroup.LinkTeam(ctx, g, team); errors.Is(err, usergroup.ErrAlreadyLinked) {
					err = nil
				}
			} else if linked, lerr := organization.IsUserGroupLinkedToTeam(ctx, g.ID, team.ID); lerr != nil {
				err = lerr
			} else if linked {
				err = usergroup.UnlinkTeam(ctx, g, team)
			}
			if err != nil {
				grantError(ctx, err)
				return
			}
		}
	}
	ctx.Status(http.StatusNoContent)
}

// SetProjectUserPermission grants project users a permission: membership of the project's team of that mode
// (`<project>-read|write`, Code and pull requests, linked to the project), as the Bitbucket importer creates it.
func SetProjectUserPermission(ctx *context.APIContext) {
	changeProjectUsers(ctx, true)
}

// RevokeProjectUserPermission takes the users' direct membership of the project's grant teams away.
func RevokeProjectUserPermission(ctx *context.APIContext) {
	changeProjectUsers(ctx, false)
}

func changeProjectUsers(ctx *context.APIContext, grant bool) {
	if !orgWideToken(ctx) {
		return
	}
	names, mode, ok := grantRequest(ctx, true, grant)
	if !ok {
		return
	}
	users, ok := grantUsers(ctx, names)
	if !ok {
		return
	}
	if teams, ok := grantTeams(ctx, nil, mode); ok {
		setUserTeams(ctx, teams, users, mode)
	}
}

// SetProjectGroupPermission grants user groups a project permission: a link to the project's team of that mode.
func SetProjectGroupPermission(ctx *context.APIContext) {
	changeProjectGroups(ctx, true)
}

// RevokeProjectGroupPermission unlinks the user groups from the project's grant teams.
func RevokeProjectGroupPermission(ctx *context.APIContext) {
	changeProjectGroups(ctx, false)
}

func changeProjectGroups(ctx *context.APIContext, grant bool) {
	if !orgWideToken(ctx) {
		return
	}
	names, mode, ok := grantRequest(ctx, true, grant)
	if !ok {
		return
	}
	groups, ok := grantGroups(ctx, names)
	if !ok {
		return
	}
	if teams, ok := grantTeams(ctx, nil, mode); ok {
		setGroupTeams(ctx, teams, groups, mode)
	}
}

// SetRepoUserPermission makes the users collaborators of the repository at the permission, as the native
// collaborator API does.
func SetRepoUserPermission(ctx *context.APIContext) {
	names, mode, ok := grantRequest(ctx, false, true)
	if !ok {
		return
	}
	users, ok := grantUsers(ctx, names)
	if !ok {
		return
	}
	r := ctx.Repo().Repository
	for _, u := range users {
		if err := repo_module.AddCollaborator(ctx, r, u, mode); err != nil {
			grantError(ctx, err)
			return
		}
		if err := repo_module.ChangeCollaborationAccessMode(ctx, r, u.ID, mode); err != nil {
			grantError(ctx, err)
			return
		}
	}
	ctx.Status(http.StatusNoContent)
}

// RevokeRepoUserPermission removes the users as collaborators of the repository.
func RevokeRepoUserPermission(ctx *context.APIContext) {
	names, _, ok := grantRequest(ctx, false, false)
	if !ok {
		return
	}
	users, ok := grantUsers(ctx, names)
	if !ok {
		return
	}
	for _, u := range users {
		if err := repo_module.DeleteCollaboration(ctx, ctx.Repo().Repository, u.ID); err != nil {
			grantError(ctx, err)
			return
		}
	}
	ctx.Status(http.StatusNoContent)
}

// SetRepoGroupPermission grants user groups a repository permission: a link to the repository's team of that mode
// (`<project>-<repo>-read|write`, holding only the repository). Teams and their links are organization owners'
// business, as in the native API.
func SetRepoGroupPermission(ctx *context.APIContext) {
	changeRepoGroups(ctx, true)
}

// RevokeRepoGroupPermission unlinks the user groups from the repository's grant teams.
func RevokeRepoGroupPermission(ctx *context.APIContext) {
	changeRepoGroups(ctx, false)
}

func changeRepoGroups(ctx *context.APIContext, grant bool) {
	if !ctx.IsUserSiteAdmin() {
		if owner, err := organization.OrgFromUser(ctx.Repo().Owner).IsActingOwner(ctx, ctx.Doer()); err != nil {
			serverError(ctx, "IsActingOwner", err)
			return
		} else if !owner {
			ctx.Error(http.StatusForbidden, "", "Only an organization owner may change group permissions.")
			return
		}
	}
	names, mode, ok := grantRequest(ctx, false, grant)
	if !ok {
		return
	}
	groups, ok := grantGroups(ctx, names)
	if !ok {
		return
	}
	ctx.SetOrg(&context.APIOrganization{Organization: organization.OrgFromUser(ctx.Repo().Owner)})
	if teams, ok := grantTeams(ctx, ctx.Repo().Repository, mode); ok {
		setGroupTeams(ctx, teams, groups, mode)
	}
}
