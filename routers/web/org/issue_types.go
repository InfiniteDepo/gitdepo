// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package org

import (
	"errors"
	"html"
	"net/http"
	"strconv"
	"strings"

	issues_model "forgejo.org/models/issues"
	"forgejo.org/modules/base"
	"forgejo.org/modules/util"
	shared_user "forgejo.org/routers/web/shared/user"
	"forgejo.org/services/context"
)

const tplSettingsIssueTypes base.TplName = "org/settings/issue_types"

func issueTypesLink(ctx *context.Context) string {
	return ctx.Org.OrgLink + "/settings/issue_types"
}

// IssueTypes shows the organization's issue types and fields
func IssueTypes(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("org.settings.issue_types")
	ctx.Data["PageIsOrgSettings"] = true
	ctx.Data["PageIsOrgSettingsIssueTypes"] = true
	if err := shared_user.LoadHeaderCount(ctx); err != nil {
		ctx.ServerError("LoadHeaderCount", err)
		return
	}
	types, err := issues_model.GetIssueTypesByOrgID(ctx, ctx.Org.Organization.ID)
	if err != nil {
		ctx.ServerError("GetIssueTypesByOrgID", err)
		return
	}
	fields, err := issues_model.GetIssueFieldsByOrgID(ctx, ctx.Org.Organization.ID)
	if err != nil {
		ctx.ServerError("GetIssueFieldsByOrgID", err)
		return
	}
	ctx.Data["IssueTypes"] = types
	ctx.Data["IssueFields"] = fields
	ctx.Data["IssueTypeIcons"] = issues_model.IssueTypeIcons
	ctx.Data["IssueFieldTypes"] = issues_model.IssueFieldTypes
	ctx.HTML(http.StatusOK, tplSettingsIssueTypes)
}

// issueTypesDone redirects to the settings page, with the refusal of a change as a flash message.
func issueTypesDone(ctx *context.Context, err error) {
	switch {
	case err == nil:
		ctx.Flash.Success(ctx.Tr("org.settings.issue_types_saved"))
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound("", err)
		return
	case errors.Is(err, util.ErrAlreadyExist):
		ctx.Flash.Error(ctx.Tr("org.settings.issue_types_name_taken"))
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Flash.Error(html.EscapeString(err.Error()))
	default:
		ctx.ServerError("issue types", err)
		return
	}
	ctx.Redirect(issueTypesLink(ctx))
}

// IssueTypePost creates (no id) or updates an issue type
func IssueTypePost(ctx *context.Context) {
	t := &issues_model.IssueType{OrgID: ctx.Org.Organization.ID}
	if id := ctx.FormInt64("id"); id != 0 {
		var err error
		if t, err = issues_model.GetIssueType(ctx, ctx.Org.Organization.ID, id); err != nil {
			issueTypesDone(ctx, err)
			return
		}
	}
	t.Name, t.Icon, t.Color = ctx.FormString("name"), ctx.FormString("icon"), ctx.FormString("color")
	issueTypesDone(ctx, issues_model.SaveIssueType(ctx, t))
}

// IssueTypeDelete deletes an issue type
func IssueTypeDelete(ctx *context.Context) {
	issueTypesDone(ctx, issues_model.DeleteIssueType(ctx, ctx.Org.Organization.ID, ctx.FormInt64("id")))
}

// IssueFieldPost creates (no id) or updates a field. A new field's options are one per line; an existing field's
// are option_id/option_name pairs, so a renamed option keeps its ID and values (an empty name removes the option,
// ID 0 adds one).
func IssueFieldPost(ctx *context.Context) {
	f := &issues_model.IssueField{OrgID: ctx.Org.Organization.ID, Type: ctx.FormString("type")}
	if id := ctx.FormInt64("id"); id != 0 {
		var err error
		if f, err = issues_model.GetIssueField(ctx, ctx.Org.Organization.ID, id); err != nil {
			issueTypesDone(ctx, err)
			return
		}
	}
	f.Name = ctx.FormString("name")
	f.Options = nil
	if f.Type == issues_model.IssueFieldTypeSingleSelect {
		if names, ok := ctx.Req.Form["option_name"]; ok && f.ID != 0 {
			ids := ctx.Req.Form["option_id"]
			if len(ids) != len(names) {
				ctx.Error(http.StatusBadRequest)
				return
			}
			for i, name := range names {
				id, err := strconv.ParseInt(ids[i], 10, 64)
				if err != nil {
					ctx.Error(http.StatusBadRequest)
					return
				}
				if strings.TrimSpace(name) != "" {
					f.Options = append(f.Options, &issues_model.IssueFieldOption{ID: id, Name: name})
				}
			}
		} else {
			for line := range strings.SplitSeq(ctx.FormString("options"), "\n") {
				if line = strings.TrimSpace(line); line != "" {
					f.Options = append(f.Options, &issues_model.IssueFieldOption{Name: line})
				}
			}
		}
	}
	issueTypesDone(ctx, issues_model.SaveIssueField(ctx, f))
}

// IssueFieldDelete deletes a field with its values
func IssueFieldDelete(ctx *context.Context) {
	issueTypesDone(ctx, issues_model.DeleteIssueField(ctx, ctx.Org.Organization.ID, ctx.FormInt64("id")))
}
