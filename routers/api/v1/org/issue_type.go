// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package org

import (
	"errors"
	"net/http"

	issues_model "forgejo.org/models/issues"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/services/context"
	"forgejo.org/services/convert"
)

func issueTypeError(ctx *context.APIContext, err error) {
	switch {
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound()
	case errors.Is(err, util.ErrAlreadyExist):
		ctx.Error(http.StatusConflict, "", err.Error())
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusUnprocessableEntity, "", err.Error())
	default:
		ctx.InternalServerError(err)
	}
}

// ListIssueTypes lists the issue types of an organization
func ListIssueTypes(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/issue_types organization orgListIssueTypes
	// ---
	// summary: List an organization's issue types
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/IssueTypeList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	types, err := issues_model.GetIssueTypesByOrgID(ctx, ctx.Org().Organization.ID)
	if err != nil {
		ctx.InternalServerError(err)
		return
	}
	res := make([]*api.IssueType, 0, len(types))
	for _, t := range types {
		res = append(res, convert.ToIssueType(t))
	}
	ctx.JSON(http.StatusOK, res)
}

// GetIssueType gets an issue type of an organization
func GetIssueType(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/issue_types/{id} organization orgGetIssueType
	// ---
	// summary: Get an issue type of an organization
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
	//   description: id of the issue type
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/IssueType"
	//   "404":
	//     "$ref": "#/responses/notFound"
	t, err := issues_model.GetIssueType(ctx, ctx.Org().Organization.ID, ctx.ParamsInt64(":id"))
	if err != nil {
		issueTypeError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToIssueType(t))
}

// CreateIssueType creates an issue type of an organization
func CreateIssueType(ctx *context.APIContext) {
	// swagger:operation POST /orgs/{org}/issue_types organization orgCreateIssueType
	// ---
	// summary: Create an issue type of an organization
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
	//   schema:
	//     "$ref": "#/definitions/CreateIssueTypeOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/IssueType"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"
	if !orgWideToken(ctx) {
		return
	}
	form := web.GetForm(ctx).(*api.CreateIssueTypeOption)
	t := &issues_model.IssueType{OrgID: ctx.Org().Organization.ID, Name: form.Name, Icon: form.Icon, Color: form.Color}
	if err := issues_model.SaveIssueType(ctx, t); err != nil {
		issueTypeError(ctx, err)
		return
	}
	ctx.JSON(http.StatusCreated, convert.ToIssueType(t))
}

// EditIssueType edits an issue type of an organization
func EditIssueType(ctx *context.APIContext) {
	// swagger:operation PATCH /orgs/{org}/issue_types/{id} organization orgEditIssueType
	// ---
	// summary: Edit an issue type of an organization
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
	//   description: id of the issue type
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditIssueTypeOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/IssueType"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"
	if !orgWideToken(ctx) {
		return
	}
	form := web.GetForm(ctx).(*api.EditIssueTypeOption)
	t, err := issues_model.GetIssueType(ctx, ctx.Org().Organization.ID, ctx.ParamsInt64(":id"))
	if err != nil {
		issueTypeError(ctx, err)
		return
	}
	if form.Name != nil {
		t.Name = *form.Name
	}
	if form.Icon != nil {
		t.Icon = *form.Icon
	}
	if form.Color != nil {
		t.Color = *form.Color
	}
	if err := issues_model.SaveIssueType(ctx, t); err != nil {
		issueTypeError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToIssueType(t))
}

// DeleteIssueType deletes an issue type of an organization
func DeleteIssueType(ctx *context.APIContext) {
	// swagger:operation DELETE /orgs/{org}/issue_types/{id} organization orgDeleteIssueType
	// ---
	// summary: Delete an issue type of an organization; its issues have no type afterwards
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the issue type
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
	if !orgWideToken(ctx) {
		return
	}
	if err := issues_model.DeleteIssueType(ctx, ctx.Org().Organization.ID, ctx.ParamsInt64(":id")); err != nil {
		issueTypeError(ctx, err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

func fieldOptions(options []*api.IssueFieldSelectOption) []*issues_model.IssueFieldOption {
	res := make([]*issues_model.IssueFieldOption, 0, len(options))
	for _, o := range options {
		if o != nil {
			res = append(res, &issues_model.IssueFieldOption{ID: o.ID, Name: o.Name})
		}
	}
	return res
}

// ListIssueFields lists the issue fields of an organization
func ListIssueFields(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/issue_fields organization orgListIssueFields
	// ---
	// summary: List an organization's issue fields
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/IssueFieldList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	fields, err := issues_model.GetIssueFieldsByOrgID(ctx, ctx.Org().Organization.ID)
	if err != nil {
		ctx.InternalServerError(err)
		return
	}
	res := make([]*api.IssueField, 0, len(fields))
	for _, f := range fields {
		res = append(res, convert.ToIssueField(f))
	}
	ctx.JSON(http.StatusOK, res)
}

// GetIssueField gets an issue field of an organization
func GetIssueField(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/issue_fields/{id} organization orgGetIssueField
	// ---
	// summary: Get an issue field of an organization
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
	//   description: id of the issue field
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/IssueField"
	//   "404":
	//     "$ref": "#/responses/notFound"
	f, err := issues_model.GetIssueField(ctx, ctx.Org().Organization.ID, ctx.ParamsInt64(":id"))
	if err != nil {
		issueTypeError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToIssueField(f))
}

// CreateIssueField creates an issue field of an organization
func CreateIssueField(ctx *context.APIContext) {
	// swagger:operation POST /orgs/{org}/issue_fields organization orgCreateIssueField
	// ---
	// summary: Create an issue field of an organization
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
	//   schema:
	//     "$ref": "#/definitions/CreateIssueFieldOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/IssueField"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"
	if !orgWideToken(ctx) {
		return
	}
	form := web.GetForm(ctx).(*api.CreateIssueFieldOption)
	f := &issues_model.IssueField{OrgID: ctx.Org().Organization.ID, Name: form.Name, Type: form.Type, Options: fieldOptions(form.Options)}
	for _, o := range f.Options {
		if o.ID != 0 {
			ctx.Error(http.StatusUnprocessableEntity, "", "a new field's options have no IDs")
			return
		}
	}
	if err := issues_model.SaveIssueField(ctx, f); err != nil {
		issueTypeError(ctx, err)
		return
	}
	ctx.JSON(http.StatusCreated, convert.ToIssueField(f))
}

// EditIssueField edits an issue field of an organization
func EditIssueField(ctx *context.APIContext) {
	// swagger:operation PATCH /orgs/{org}/issue_fields/{id} organization orgEditIssueField
	// ---
	// summary: Edit an issue field of an organization. Options, when given, replace the field's options; options left out are deleted with their values.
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
	//   description: id of the issue field
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditIssueFieldOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/IssueField"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"
	if !orgWideToken(ctx) {
		return
	}
	form := web.GetForm(ctx).(*api.EditIssueFieldOption)
	f, err := issues_model.GetIssueField(ctx, ctx.Org().Organization.ID, ctx.ParamsInt64(":id"))
	if err != nil {
		issueTypeError(ctx, err)
		return
	}
	if form.Name != nil {
		f.Name = *form.Name
	}
	if form.Options != nil {
		f.Options = fieldOptions(form.Options)
	}
	if err := issues_model.SaveIssueField(ctx, f); err != nil {
		issueTypeError(ctx, err)
		return
	}
	if f, err = issues_model.GetIssueField(ctx, f.OrgID, f.ID); err != nil {
		ctx.InternalServerError(err)
		return
	}
	ctx.JSON(http.StatusOK, convert.ToIssueField(f))
}

// DeleteIssueField deletes an issue field of an organization
func DeleteIssueField(ctx *context.APIContext) {
	// swagger:operation DELETE /orgs/{org}/issue_fields/{id} organization orgDeleteIssueField
	// ---
	// summary: Delete an issue field of an organization with its values
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the issue field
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
	if !orgWideToken(ctx) {
		return
	}
	if err := issues_model.DeleteIssueField(ctx, ctx.Org().Organization.ID, ctx.ParamsInt64(":id")); err != nil {
		issueTypeError(ctx, err)
		return
	}
	ctx.Status(http.StatusNoContent)
}
