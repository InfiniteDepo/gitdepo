// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"net/http"

	user_model "forgejo.org/models/user"
	"forgejo.org/modules/base"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/services/context"
	repo_service "forgejo.org/services/repository"
)

const tplDefaultBranchProtection base.TplName = "admin/default_branch_protection"

// DefaultBranchProtection shows the site setting of the default branch protection of new repositories
func DefaultBranchProtection(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.default_branch_protection")
	ctx.Data["PageIsAdminDefaultBranchProtection"] = true
	s := setting.Config().DefaultBranchProtection.Value(ctx)
	ctx.Data["Enabled"] = s.Enabled()
	ctx.Data["OrgOwnersCanRelax"] = s.OrgOwnersCanRelax
	if s.UpdatedUnix > 0 {
		ctx.Data["UpdatedUnix"] = timeutil.TimeStamp(s.UpdatedUnix)
		ctx.Data["UpdatedBy"] = "-"
		if u, err := user_model.GetPossibleUserByID(ctx, s.UpdatedBy); err == nil {
			ctx.Data["UpdatedBy"] = u.Name
		}
	}
	ctx.HTML(http.StatusOK, tplDefaultBranchProtection)
}

// DefaultBranchProtectionPost stores the site setting
func DefaultBranchProtectionPost(ctx *context.Context) {
	if err := repo_service.SetDefaultBranchProtection(ctx, ctx.Doer, ctx.FormBool("enabled"), ctx.FormBool("org_owners_can_relax")); err != nil {
		ctx.ServerError("SetDefaultBranchProtection", err)
		return
	}
	ctx.Flash.Success(ctx.Tr("admin.default_branch_protection.saved"))
	ctx.Redirect(setting.AppSubURL + "/admin/default-branch-protection")
}
