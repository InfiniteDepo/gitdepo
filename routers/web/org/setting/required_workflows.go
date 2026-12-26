// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"errors"
	"net/http"
	"strings"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/modules/base"
	"forgejo.org/modules/util"
	shared_user "forgejo.org/routers/web/shared/user"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/services/context"
	"forgejo.org/services/convert"
)

const tplSettingsRequiredWorkflows base.TplName = "org/settings/required_workflows"

func requiredWorkflowsLink(ctx *context.Context) string {
	return ctx.Org.OrgLink + "/settings/actions/required_workflows"
}

// splitList splits a comma or newline separated form value.
func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' })
}

// RequiredWorkflows lists the required workflows of the organization. The route is for organization owners only.
func RequiredWorkflows(ctx *context.Context) {
	if err := shared_user.LoadHeaderCount(ctx); err != nil {
		ctx.ServerError("LoadHeaderCount", err)
		return
	}
	rws, err := actions_model.FindRequiredWorkflows(ctx, ctx.Org.Organization.ID)
	if err != nil {
		ctx.ServerError("FindRequiredWorkflows", err)
		return
	}
	list, err := convert.ToRequiredWorkflows(ctx, rws)
	if err != nil {
		ctx.ServerError("ToRequiredWorkflows", err)
		return
	}
	ctx.Data["Title"] = ctx.Tr("actions.required_workflows")
	ctx.Data["PageIsSharedSettingsRequiredWorkflows"] = true
	ctx.Data["RequiredWorkflows"] = list
	ctx.Data["Link"] = requiredWorkflowsLink(ctx)
	ctx.HTML(http.StatusOK, tplSettingsRequiredWorkflows)
}

// RequiredWorkflowsCreatePost creates a required workflow of the organization.
func RequiredWorkflowsCreatePost(ctx *context.Context) {
	target, ok := actions_model.ParseRequiredWorkflowTarget(ctx.FormString("target"))
	if !ok {
		ctx.Error(http.StatusBadRequest)
		return
	}
	_, err := actions_service.CreateRequiredWorkflow(ctx, ctx.Doer.ID, ctx.Org.Organization.ID, actions_service.CreateRequiredWorkflowOptions{
		Name: ctx.FormString("name"), Repo: ctx.FormString("repository"), Path: ctx.FormString("path"), Ref: ctx.FormString("ref"),
		Target: target, TargetRepos: splitList(ctx.FormString("target_repositories")), TargetPattern: ctx.FormString("target_pattern"),
		BranchPatterns: splitList(ctx.FormString("branch_patterns")),
	})
	switch {
	case errors.Is(err, util.ErrAlreadyExist):
		ctx.Flash.Error(ctx.Tr("actions.required_workflows.name_taken"))
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Flash.Error(ctx.Tr("actions.required_workflows.invalid", err.Error()))
	case err != nil:
		ctx.ServerError("CreateRequiredWorkflow", err)
		return
	default:
		ctx.Flash.Success(ctx.Tr("actions.required_workflows.created"))
	}
	ctx.Redirect(requiredWorkflowsLink(ctx))
}

// RequiredWorkflowsDeletePost deletes a required workflow of the organization.
func RequiredWorkflowsDeletePost(ctx *context.Context) {
	if err := actions_model.DeleteRequiredWorkflow(ctx, ctx.Org.Organization.ID, ctx.ParamsInt64("id")); err != nil {
		if errors.Is(err, util.ErrNotExist) {
			ctx.NotFound("DeleteRequiredWorkflow", err)
			return
		}
		ctx.ServerError("DeleteRequiredWorkflow", err)
		return
	}
	ctx.Flash.Success(ctx.Tr("actions.required_workflows.deleted"))
	ctx.JSONRedirect(requiredWorkflowsLink(ctx))
}
