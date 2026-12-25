// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package org

import (
	"errors"
	"net/http"

	actions_model "forgejo.org/models/actions"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/services/actions"
	"forgejo.org/services/context"
	"forgejo.org/services/convert"
)

// ListRequiredWorkflows lists the required workflows of an organization
func ListRequiredWorkflows(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/actions/required_workflows organization orgListRequiredWorkflows
	// ---
	// summary: List the required workflows of an organization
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
	//     "$ref": "#/responses/RequiredWorkflowList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	if !orgWideToken(ctx) {
		return
	}
	rws, err := actions_model.FindRequiredWorkflows(ctx, ctx.Org().Organization.ID)
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "FindRequiredWorkflows", err)
		return
	}
	out, err := convert.ToRequiredWorkflows(ctx, rws)
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "ToRequiredWorkflows", err)
		return
	}
	ctx.JSON(http.StatusOK, out)
}

// CreateRequiredWorkflow creates a required workflow of an organization
func CreateRequiredWorkflow(ctx *context.APIContext) {
	// swagger:operation POST /orgs/{org}/actions/required_workflows organization orgCreateRequiredWorkflow
	// ---
	// summary: Create a required workflow of an organization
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
	//     "$ref": "#/definitions/CreateRequiredWorkflowOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/RequiredWorkflow"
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
	form := web.GetForm(ctx).(*api.CreateRequiredWorkflowOption)
	target, ok := actions_model.ParseRequiredWorkflowTarget(form.Target)
	if !ok {
		ctx.Error(http.StatusUnprocessableEntity, "Target", "target must be all, selected or pattern")
		return
	}
	rw, err := actions.CreateRequiredWorkflow(ctx, ctx.Doer().ID, ctx.Org().Organization.ID, actions.CreateRequiredWorkflowOptions{
		Name: form.Name, Repo: form.Repository, Path: form.Path, Ref: form.Ref, Target: target,
		TargetRepos: form.TargetRepositories, TargetPattern: form.TargetPattern, BranchPatterns: form.BranchPatterns,
	})
	switch {
	case errors.Is(err, util.ErrAlreadyExist):
		ctx.Error(http.StatusConflict, "CreateRequiredWorkflow", err)
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusUnprocessableEntity, "CreateRequiredWorkflow", err)
	case err != nil:
		ctx.Error(http.StatusInternalServerError, "CreateRequiredWorkflow", err)
	default:
		out, err := convert.ToRequiredWorkflows(ctx, []*actions_model.RequiredWorkflow{rw})
		if err != nil {
			ctx.Error(http.StatusInternalServerError, "ToRequiredWorkflows", err)
			return
		}
		ctx.JSON(http.StatusCreated, out[0])
	}
}

// DeleteRequiredWorkflow deletes a required workflow of an organization
func DeleteRequiredWorkflow(ctx *context.APIContext) {
	// swagger:operation DELETE /orgs/{org}/actions/required_workflows/{id} organization orgDeleteRequiredWorkflow
	// ---
	// summary: Delete a required workflow of an organization
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the required workflow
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
	if err := actions_model.DeleteRequiredWorkflow(ctx, ctx.Org().Organization.ID, ctx.ParamsInt64("id")); err != nil {
		if errors.Is(err, util.ErrNotExist) {
			ctx.NotFound()
			return
		}
		ctx.Error(http.StatusInternalServerError, "DeleteRequiredWorkflow", err)
		return
	}
	ctx.Status(http.StatusNoContent)
}
