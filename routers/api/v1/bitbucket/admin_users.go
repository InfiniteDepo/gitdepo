// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	stdCtx "context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"forgejo.org/models"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	user_model "forgejo.org/models/user"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/services/context"
	"forgejo.org/services/usergroup"

	"xorm.io/builder"
)

// The admin endpoints map Bitbucket's groups onto gitdepo's user groups (Site administration → User groups), as the
// permission endpoints do. They are a site administrator's, with a token of the admin scope.

// DetailedUser is Bitbucket's RestDetailedUser.
type DetailedUser struct {
	User
	DirectoryName               string `json:"directoryName"`
	Deletable                   bool   `json:"deletable"`
	MutableDetails              bool   `json:"mutableDetails"`
	MutableGroups               bool   `json:"mutableGroups"`
	CreatedTimestamp            int64  `json:"createdTimestamp"`
	LastAuthenticationTimestamp int64  `json:"lastAuthenticationTimestamp,omitempty"`
}

// DetailedGroup is Bitbucket's RestDetailedGroup.
type DetailedGroup struct {
	Name      string `json:"name"`
	Deletable bool   `json:"deletable"`
}

// localDirectory is the directory name of a user who signs in with gitdepo's own password.
const localDirectory = "gitdepo internal directory"

func toDetailedUsers(ctx *context.APIContext, users []*user_model.User) ([]*DetailedUser, error) {
	directories := map[int64]string{0: localDirectory}
	values := make([]*DetailedUser, 0, len(users))
	for _, u := range users {
		name, ok := directories[u.LoginSource]
		if !ok {
			source, err := auth_model.GetSourceByID(ctx, u.LoginSource)
			if err != nil && !auth_model.IsErrSourceNotExist(err) {
				return nil, err
			} else if err == nil {
				name = source.Name
			}
			directories[u.LoginSource] = name
		}
		values = append(values, &DetailedUser{
			User:          *toLinkedUser(ctx, u),
			DirectoryName: name,
			// the native admin API refuses to delete yourself
			Deletable:                   u.ID != ctx.Doer().ID,
			MutableDetails:              u.LoginSource == 0,
			MutableGroups:               true,
			CreatedTimestamp:            int64(u.CreatedUnix) * 1000,
			LastAuthenticationTimestamp: int64(u.LastLoginUnix) * 1000,
		})
	}
	return values, nil
}

// userPage answers a page of the individual users a condition finds, by name, narrowed by `filter`.
func userPage(ctx *context.APIContext, cond builder.Cond) {
	start, limit := pageParams(ctx)
	cond = cond.And(builder.In("type", user_model.UserTypeIndividual, user_model.UserTypeRemoteUser),
		builder.Eq{"trashed_unix": 0}, nameFilter(ctx, "lower_name"))
	users := make([]*user_model.User, 0, limit+1)
	if err := db.GetEngine(ctx).Where(cond).OrderBy("lower_name").Limit(limit+1, start).Find(&users); err != nil {
		serverError(ctx, "FindUsers", err)
		return
	}
	values, err := toDetailedUsers(ctx, users)
	if err != nil {
		serverError(ctx, "toDetailedUsers", err)
		return
	}
	ctx.JSON(http.StatusOK, newPage(values, start, limit))
}

// groupPage answers a page of the user groups a condition finds, by name, narrowed by `filter`.
func groupPage(ctx *context.APIContext, cond builder.Cond) {
	start, limit := pageParams(ctx)
	groups := make([]*organization.UserGroup, 0, limit+1)
	if err := db.GetEngine(ctx).Where(cond.And(nameFilter(ctx, "lower_name"))).OrderBy("lower_name").Limit(limit+1, start).Find(&groups); err != nil {
		serverError(ctx, "FindUserGroups", err)
		return
	}
	values := make([]*DetailedGroup, 0, len(groups))
	for _, g := range groups {
		values = append(values, &DetailedGroup{Name: g.Name, Deletable: true})
	}
	ctx.JSON(http.StatusOK, newPage(values, start, limit))
}

// AdminListUsers answers every user, by name; `filter` matches the name, full name or email address.
func AdminListUsers(ctx *context.APIContext) {
	start, limit := pageParams(ctx)
	users, err := user_model.FindUsers(ctx, &user_model.SearchUserOptions{
		Actor:         ctx.Doer(),
		Keyword:       ctx.FormTrim("filter"),
		Type:          user_model.UserTypeIndividual,
		SearchByEmail: true,
	}, start, limit+1)
	if err != nil {
		serverError(ctx, "FindUsers", err)
		return
	}
	values, err := toDetailedUsers(ctx, users)
	if err != nil {
		serverError(ctx, "toDetailedUsers", err)
		return
	}
	ctx.JSON(http.StatusOK, newPage(values, start, limit))
}

// AdminListGroups answers the user groups, by name.
func AdminListGroups(ctx *context.APIContext) {
	groupPage(ctx, builder.NewCond())
}

// adminGroup loads a user group by name; on false it has answered 404.
func adminGroup(ctx *context.APIContext, name string) (*organization.UserGroup, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		writeNotFound(ctx, exNoSuchGroup, "No group was named.")
		return nil, false
	}
	g, err := organization.GetUserGroupByName(ctx, name)
	if organization.IsErrUserGroupNotExist(err) {
		writeNotFound(ctx, exNoSuchGroup, fmt.Sprintf("Group %s does not exist.", name))
		return nil, false
	} else if err != nil {
		serverError(ctx, "GetUserGroupByName", err)
		return nil, false
	}
	return g, true
}

// adminUser loads an individual user by name; on false it has answered 404.
func adminUser(ctx *context.APIContext, name string) (*user_model.User, bool) {
	u, err := user_model.GetUserByName(ctx, name)
	if err != nil && !user_model.IsErrUserNotExist(err) {
		serverError(ctx, "GetUserByName", err)
		return nil, false
	}
	if err != nil || !u.IsIndividual() {
		writeNotFound(ctx, exNoSuchUser, fmt.Sprintf("User %s does not exist.", name))
		return nil, false
	}
	return u, true
}

// CreateGroup creates a user group (`name`) with no roles, through the native user group service.
func CreateGroup(ctx *context.APIContext) {
	name := ctx.FormTrim("name")
	if !validRepoFields(ctx, &api.CreateUserGroupOption{Name: name}) {
		return
	}
	group := &organization.UserGroup{Name: name}
	if err := usergroup.CreateGroup(ctx, group); err != nil {
		if organization.IsErrUserGroupAlreadyExist(err) {
			ctx.Error(http.StatusConflict, "", fmt.Sprintf("A group named %s already exists.", name))
		} else {
			serverError(ctx, "CreateGroup", err)
		}
		return
	}
	ctx.JSON(http.StatusOK, &DetailedGroup{Name: group.Name, Deletable: true})
}

// DeleteGroup deletes a user group (`name`), its team links and memberships, through the native user group service.
func DeleteGroup(ctx *context.APIContext) {
	group, ok := adminGroup(ctx, ctx.FormTrim("name"))
	if !ok {
		return
	}
	if err := usergroup.DeleteGroup(ctx, group); err != nil {
		groupWriteError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, &DetailedGroup{Name: group.Name, Deletable: true})
}

func groupWriteError(ctx *context.APIContext, err error) {
	switch {
	case organization.IsErrLastOrgOwner(err) || models.IsErrDeleteLastAdminUser(err):
		ctx.Error(http.StatusConflict, "", err)
	case errors.Is(err, util.ErrPermissionDenied):
		ctx.Error(http.StatusForbidden, "", err)
	default:
		serverError(ctx, "UserGroup", err)
	}
}

func memberIDsOf(groupID int64) *builder.Builder {
	return builder.Select("uid").From("user_group_user").Where(builder.Eq{"group_id": groupID})
}

func groupIDsOf(userID int64) *builder.Builder {
	return builder.Select("group_id").From("user_group_user").Where(builder.Eq{"uid": userID})
}

// ListGroupMembers answers the members of the user group `context`.
func ListGroupMembers(ctx *context.APIContext) {
	if g, ok := adminGroup(ctx, ctx.FormTrim("context")); ok {
		userPage(ctx, builder.In("id", memberIDsOf(g.ID)))
	}
}

// ListGroupNonMembers answers the users who are no member of the user group `context`.
func ListGroupNonMembers(ctx *context.APIContext) {
	if g, ok := adminGroup(ctx, ctx.FormTrim("context")); ok {
		userPage(ctx, builder.NotIn("id", memberIDsOf(g.ID)))
	}
}

// ListUserGroups answers the user groups of the user `context`.
func ListUserGroups(ctx *context.APIContext) {
	if u, ok := adminUser(ctx, ctx.FormTrim("context")); ok {
		groupPage(ctx, builder.In("id", groupIDsOf(u.ID)))
	}
}

// ListUserNonGroups answers the user groups the user `context` is no member of.
func ListUserNonGroups(ctx *context.APIContext) {
	if u, ok := adminUser(ctx, ctx.FormTrim("context")); ok {
		groupPage(ctx, builder.NotIn("id", groupIDsOf(u.ID)))
	}
}

// pickerRequest is Bitbucket's UserPickerContext and GroupPickerContext: a group and a user, one in each field.
type pickerRequest struct {
	Context  string `json:"context"`
	ItemName string `json:"itemName"`
}

// membersRequest is Bitbucket's GroupAndUsers and UserAndGroups.
type membersRequest struct {
	Group  string   `json:"group"`
	Users  []string `json:"users"`
	User   string   `json:"user"`
	Groups []string `json:"groups"`
}

// nonEmpty drops the empty names of a list.
func nonEmpty(names []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return strings.TrimSpace(n) == "" })
}

// addMembers adds every user to every group (each list loaded before anything is added), through the native user
// group service, in one transaction: a failure adds nobody. Already a member is no error.
func addMembers(ctx *context.APIContext, groupNames, userNames []string) {
	groupNames, userNames = nonEmpty(groupNames), nonEmpty(userNames)
	if len(groupNames) == 0 || len(userNames) == 0 || len(groupNames) > maxLimit || len(userNames) > maxLimit {
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("Name between 1 and %d users and groups.", maxLimit))
		return
	}
	groups := make([]*organization.UserGroup, 0, len(groupNames))
	for _, name := range groupNames {
		g, ok := adminGroup(ctx, name)
		if !ok {
			return
		}
		groups = append(groups, g)
	}
	users := make([]*user_model.User, 0, len(userNames))
	for _, name := range userNames {
		u, ok := adminUser(ctx, name)
		if !ok {
			return
		}
		users = append(users, u)
	}
	err := db.WithTx(ctx, func(ctx stdCtx.Context) error {
		for _, g := range groups {
			for _, u := range users {
				// AddMember's ErrAlreadyMember would roll the whole transaction back: skip members first
				if isMember, err := organization.IsUserGroupMember(ctx, g.ID, u.ID); err != nil {
					return err
				} else if isMember {
					continue
				}
				if err := usergroup.AddMember(ctx, g, u); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		groupWriteError(ctx, err)
		return
	}
	ctx.Status(http.StatusOK)
}

// removeMember removes a user from a user group through the native user group service, whichever way they were
// added, as the native admin API.
func removeMember(ctx *context.APIContext, groupName, userName string) {
	g, ok := adminGroup(ctx, groupName)
	if !ok {
		return
	}
	u, ok := adminUser(ctx, userName)
	if !ok {
		return
	}
	if isMember, err := organization.IsUserGroupMember(ctx, g.ID, u.ID); err != nil {
		serverError(ctx, "IsUserGroupMember", err)
		return
	} else if !isMember {
		writeNotFound(ctx, exNoSuchEntity, fmt.Sprintf("User %s is not a member of group %s.", u.Name, g.Name))
		return
	}
	if err := usergroup.RemoveMember(ctx, g, u.ID); err != nil {
		groupWriteError(ctx, err)
		return
	}
	ctx.Status(http.StatusOK)
}

// AddGroupMember adds the user `itemName` to the group `context`.
func AddGroupMember(ctx *context.APIContext) {
	var req pickerRequest
	if readJSON(ctx, &req) {
		addMembers(ctx, []string{req.Context}, []string{req.ItemName})
	}
}

// AddGroupMembers adds the users `users` to the group `group`.
func AddGroupMembers(ctx *context.APIContext) {
	var req membersRequest
	if readJSON(ctx, &req) {
		addMembers(ctx, []string{req.Group}, req.Users)
	}
}

// RemoveGroupMember removes the user `itemName` from the group `context`.
func RemoveGroupMember(ctx *context.APIContext) {
	var req pickerRequest
	if readJSON(ctx, &req) {
		removeMember(ctx, req.Context, req.ItemName)
	}
}

// AddUserGroup adds the user `context` to the group `itemName`.
func AddUserGroup(ctx *context.APIContext) {
	var req pickerRequest
	if readJSON(ctx, &req) {
		addMembers(ctx, []string{req.ItemName}, []string{req.Context})
	}
}

// AddUserGroups adds the user `user` to the groups `groups`.
func AddUserGroups(ctx *context.APIContext) {
	var req membersRequest
	if readJSON(ctx, &req) {
		addMembers(ctx, req.Groups, []string{req.User})
	}
}

// RemoveUserGroup removes the user `context` from the group `itemName`.
func RemoveUserGroup(ctx *context.APIContext) {
	var req pickerRequest
	if readJSON(ctx, &req) {
		removeMember(ctx, req.ItemName, req.Context)
	}
}
