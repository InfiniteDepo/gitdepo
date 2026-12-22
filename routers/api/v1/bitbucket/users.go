// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/structs"
	"forgejo.org/services/context"
)

// toLinkedUser is toUser with the link to the user's profile, as the user endpoints answer it.
func toLinkedUser(ctx *context.APIContext, u *user_model.User) *User {
	out := toUser(ctx, u)
	out.Links = map[string][]Link{"self": {{Href: setting.AppURL + url.PathEscape(u.Name)}}}
	return out
}

// userSearch is the native user search of the request: individuals the caller can see (public ones only for a
// token limited to public repositories), matching `filter` by name, full name or, for a signed-in caller, a visible
// email address (anonymous callers can't confirm that an address belongs to an account).
func userSearch(ctx *context.APIContext) *user_model.SearchUserOptions {
	var visible []structs.VisibleType
	if ctx.PublicOnly() {
		visible = []structs.VisibleType{structs.VisibleTypePublic}
	}
	return &user_model.SearchUserOptions{
		Actor:         ctx.Doer(),
		Keyword:       ctx.FormTrim("filter"),
		Type:          user_model.UserTypeIndividual,
		SearchByEmail: ctx.IsSigned(),
		Visible:       visible,
	}
}

// ListUsers answers the users the caller can see, by name, as the native user search.
func ListUsers(ctx *context.APIContext) {
	// a permission or group filter would narrow the list by access gitdepo doesn't map: refuse it rather than
	// answer users it doesn't apply to
	for key := range ctx.Req.URL.Query() {
		if key == "group" || key == "permission" || strings.HasPrefix(key, "permission.") {
			ctx.Error(http.StatusBadRequest, "", "The permission and group filters are not supported.")
			return
		}
	}
	start, limit := pageParams(ctx)
	users, err := user_model.FindUsers(ctx, userSearch(ctx), start, limit+1)
	if err != nil {
		serverError(ctx, "FindUsers", err)
		return
	}
	values := make([]*User, 0, len(users))
	for _, u := range users {
		values = append(values, toLinkedUser(ctx, u))
	}
	ctx.JSON(http.StatusOK, newPage(values, start, limit))
}

// visibleUser loads the individual `{userSlug}` names if the caller may see them, as the native user API decides;
// on false it has answered 404, the same for a hidden user as for a missing one.
func visibleUser(ctx *context.APIContext, slug string) (*user_model.User, bool) {
	u, err := user_model.GetUserByName(ctx, slug)
	if err != nil && !user_model.IsErrUserNotExist(err) {
		serverError(ctx, "GetUserByName", err)
		return nil, false
	}
	// a private user only to themselves and site administrators, as the native profile (individualPermsChecker)
	private := u != nil && u.Visibility == structs.VisibleTypePrivate &&
		(ctx.Doer() == nil || (ctx.Doer().ID != u.ID && !ctx.IsUserSiteAdmin()))
	if err != nil || !u.IsIndividual() || private || !user_model.IsUserVisibleToViewer(ctx, u, ctx.Doer()) ||
		(ctx.PublicOnly() && u.Visibility != structs.VisibleTypePublic) {
		writeNotFound(ctx, exNoSuchUser, fmt.Sprintf("User %s does not exist.", slug))
		return nil, false
	}
	return u, true
}

// GetUser answers one user the caller can see.
func GetUser(ctx *context.APIContext) {
	if u, ok := visibleUser(ctx, ctx.Params("userSlug")); ok {
		ctx.JSON(http.StatusOK, toLinkedUser(ctx, u))
	}
}
