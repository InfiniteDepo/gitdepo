// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"errors"
	"html"
	"net/http"
	"strconv"

	issues_model "forgejo.org/models/issues"
	"forgejo.org/modules/util"
	"forgejo.org/services/context"
	issue_service "forgejo.org/services/issue"
)

// prepareIssueTypeFields loads the issue's type and field values, and the types and fields of the repository's
// owner, for the sidebar of an issue (not a pull request) of an organization's repository.
func prepareIssueTypeFields(ctx *context.Context, issue *issues_model.Issue) {
	if issue.IsPull || !ctx.Repo.Owner.IsOrganization() {
		return
	}
	types, err := issues_model.GetIssueTypesByOrgID(ctx, ctx.Repo.Owner.ID)
	if err != nil {
		ctx.ServerError("GetIssueTypesByOrgID", err)
		return
	}
	fields, err := issues_model.GetIssueFieldsByOrgID(ctx, ctx.Repo.Owner.ID)
	if err != nil {
		ctx.ServerError("GetIssueFieldsByOrgID", err)
		return
	}
	if err := issue.LoadIssueType(ctx); err != nil {
		ctx.ServerError("LoadIssueType", err)
		return
	}
	if err := issue.LoadFieldValues(ctx); err != nil {
		ctx.ServerError("LoadFieldValues", err)
		return
	}
	values := make(map[int64]string, len(issue.FieldValues))
	for _, v := range issue.FieldValues {
		values[v.FieldID] = v.Display()
	}
	ctx.Data["IssueTypes"] = types
	ctx.Data["IssueFields"] = fields
	ctx.Data["IssueFieldValues"] = values
}

// UpdateIssueTypeFields sets the type and field values of an issue from the sidebar form: type_id (0 = none) and
// field_<id> for each field of the repository's owner (empty removes the value).
func UpdateIssueTypeFields(ctx *context.Context) {
	issue := GetActionIssue(ctx)
	if ctx.Written() {
		return
	}
	if !ctx.Repo.CanWriteIssuesOrPulls(issue.IsPull) {
		ctx.Error(http.StatusForbidden)
		return
	}
	fields, err := issues_model.GetIssueFieldsByOrgID(ctx, ctx.Repo.Repository.OwnerID)
	if err != nil {
		ctx.ServerError("GetIssueFieldsByOrgID", err)
		return
	}
	var typeID *int64
	if id := ctx.FormInt64("type_id"); ctx.Req.Form.Has("type_id") { // FormInt64 parses the form
		typeID = &id
	}
	values := make(map[int64]string, len(fields))
	for _, f := range fields {
		if name := "field_" + strconv.FormatInt(f.ID, 10); ctx.Req.Form.Has(name) {
			values[f.ID] = ctx.FormString(name)
		}
	}
	if err := issue_service.SetIssueTypeAndFields(ctx, ctx.Doer, issue, typeID, values, fields); err != nil {
		if !errors.Is(err, util.ErrInvalidArgument) {
			ctx.ServerError("SetIssueTypeAndFields", err)
			return
		}
		// the message names the field and the value, both user text
		ctx.Flash.Error(html.EscapeString(err.Error()))
	}
	ctx.Redirect(issue.Link())
}
