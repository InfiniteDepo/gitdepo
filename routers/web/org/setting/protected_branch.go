// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	git_model "forgejo.org/models/git"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/base"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	repo_setting "forgejo.org/routers/web/repo/setting"
	shared_user "forgejo.org/routers/web/shared/user"
	"forgejo.org/services/context"
	"forgejo.org/services/convert"
	"forgejo.org/services/forms"
	pull_service "forgejo.org/services/pull"
)

const (
	tplSettingsBranches        base.TplName = "org/settings/branches"
	tplSettingsProtectedBranch base.TplName = "repo/settings/protected_branch"
)

// ruleScope returns the project of the page (0 for the organization's own rules) and the page listing its rules.
// The project's rules are listed on its settings page.
func ruleScope(ctx *context.Context) (int64, string) {
	if group, ok := ctx.Data["RepoGroup"].(*repo_model.RepoGroup); ok {
		ctx.Data["RepoGroupLink"] = group.Link(ctx.Org.Organization.Name)
		return group.ID, group.Link(ctx.Org.Organization.Name) + "/-/settings"
	}
	return 0, ctx.Org.OrgLink + "/settings/branches"
}

// ProtectedBranchRules lists the branch protection rules of the organization.
func ProtectedBranchRules(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("org.settings.branches")
	ctx.Data["PageIsOrgSettings"] = true
	ctx.Data["PageIsOrgSettingsBranches"] = true
	rules, err := git_model.FindOrgProtectedBranchRules(ctx, ctx.Org.Organization.ID, 0)
	if err != nil {
		ctx.ServerError("FindOrgProtectedBranchRules", err)
		return
	}
	ctx.Data["ProtectedBranches"] = rules
	if ctx.Data["DefaultBranchProtectionMode"], err = git_model.GetOrgDefaultBranchProtection(ctx, ctx.Org.Organization.ID); err != nil {
		ctx.ServerError("GetOrgDefaultBranchProtection", err)
		return
	}
	site := setting.Config().DefaultBranchProtection.Value(ctx)
	ctx.Data["SiteDefaultBranchProtection"] = site.Enabled()
	// the server refuses "off" too (SetOrgDefaultBranchProtection)
	ctx.Data["MayTurnOffDefaultBranchProtection"] = ctx.Doer.IsAdmin || site.OrgOwnersCanRelax
	if ctx.Data["AllowCrossRepoPulls"], err = pull_service.OrgAllowsCrossRepoPulls(ctx, ctx.Org.Organization.ID); err != nil {
		ctx.ServerError("OrgAllowsCrossRepoPulls", err)
		return
	}
	ctx.Data["SiteAllowsCrossRepoPulls"] = setting.Repository.PullRequest.AllowCrossRepoInOrg
	ctx.HTML(http.StatusOK, tplSettingsBranches)
}

// CrossRepoPullsPost stores whether the organization allows pull requests between its repositories that are not
// forks of each other.
func CrossRepoPullsPost(ctx *context.Context) {
	if err := pull_service.SetOrgAllowCrossRepoPulls(ctx, ctx.Org.Organization.AsUser(), ctx.FormBool("allow")); err != nil {
		ctx.ServerError("SetOrgAllowCrossRepoPulls", err)
		return
	}
	ctx.Flash.Success(ctx.Tr("org.settings.cross_repo_pulls.saved"))
	ctx.Redirect(ctx.Org.OrgLink + "/settings/branches")
}

// DefaultBranchProtectionPost stores whether the default branch of the organization's new repositories is
// protected: "on", "off", or "" for the site setting.
func DefaultBranchProtectionPost(ctx *context.Context) {
	err := git_model.SetOrgDefaultBranchProtection(ctx, ctx.Doer, ctx.Org.Organization.AsUser(), ctx.FormString("mode"))
	if errors.Is(err, git_model.ErrRelaxDefaultBranchProtection) {
		ctx.Flash.Error(ctx.Tr("org.settings.default_branch_protection.off_refused"))
		ctx.Redirect(ctx.Org.OrgLink + "/settings/branches")
		return
	} else if errors.Is(err, util.ErrInvalidArgument) {
		ctx.Error(http.StatusBadRequest, err.Error())
		return
	} else if err != nil {
		ctx.ServerError("SetOrgDefaultBranchProtection", err)
		return
	}
	ctx.Flash.Success(ctx.Tr("org.settings.default_branch_protection.saved"))
	ctx.Redirect(ctx.Org.OrgLink + "/settings/branches")
}

// SettingsProtectedBranch renders the form of a new or existing organization or project rule, using the repository
// form.
func SettingsProtectedBranch(ctx *context.Context) {
	org := ctx.Org.Organization
	groupID, _ := ruleScope(ctx)
	rule := &git_model.ProtectedBranch{}
	if ruleName := ctx.FormString("rule_name"); ruleName != "" {
		existing, err := git_model.GetOrgProtectedBranchRuleByName(ctx, org.ID, groupID, ruleName)
		if err != nil {
			ctx.ServerError("GetOrgProtectedBranchRuleByName", err)
			return
		}
		if existing != nil {
			rule = existing
		}
	}

	ctx.Data["Title"] = ctx.Locale.TrString("repo.settings.protected_branch") + " - " + rule.RuleName
	if groupID != 0 { // the project's settings page and its header
		if err := shared_user.LoadHeaderCount(ctx); err != nil {
			ctx.ServerError("LoadHeaderCount", err)
			return
		}
		ctx.Data["PageIsViewRepoGroups"] = true
	} else {
		ctx.Data["PageIsOrgSettings"] = true
		ctx.Data["PageIsOrgSettingsBranches"] = true
	}
	ctx.Data["IsOrgRule"] = true
	ctx.Data["Owner"] = org.AsUser()
	repo_setting.SetMergeStyleData(ctx, nil)

	users, _, err := org.GetMembers(ctx, ctx.Doer)
	if err != nil {
		ctx.ServerError("GetMembers", err)
		return
	}
	teams, err := organization.FindOrgTeams(ctx, org.ID)
	if err != nil {
		ctx.ServerError("FindOrgTeams", err)
		return
	}
	repos, err := organization.GetOrgRepositories(ctx, org.ID)
	if err != nil {
		ctx.ServerError("GetOrgRepositories", err)
		return
	}
	repoIDs := []int64{}
	rows := []*api.ApprovalRule{}
	if rule.ID != 0 {
		if repoIDs, err = git_model.GetOrgProtectedBranchRuleRepoIDs(ctx, rule.ID); err != nil {
			ctx.ServerError("GetOrgProtectedBranchRuleRepoIDs", err)
			return
		}
		rows = convert.ToOrgBranchProtection(ctx, rule, nil).ApprovalRules
		report, err := pull_service.BranchRuleWarnings(ctx, nil, rule, pull_service.NewOrgOwnerViewer(ctx.Doer))
		if err != nil {
			ctx.ServerError("BranchRuleWarnings", err)
			return
		}
		ctx.Data["RuleReport"] = report
	}

	ids := func(list []int64) string { return strings.Join(base.Int64sToStrings(list), ",") }
	ctx.Data["Users"] = users
	ctx.Data["Teams"] = teams
	ctx.Data["Repos"] = repos
	ctx.Data["selected_repo_ids"] = ids(repoIDs)
	ctx.Data["whitelist_users"] = ids(rule.WhitelistUserIDs)
	ctx.Data["merge_whitelist_users"] = ids(rule.MergeWhitelistUserIDs)
	ctx.Data["approvals_whitelist_users"] = ids(rule.ApprovalsWhitelistUserIDs)
	ctx.Data["delete_allowlist_users"] = ids(rule.DeleteAllowlistUserIDs)
	ctx.Data["force_push_allowlist_users"] = ids(rule.ForcePushAllowlistUserIDs)
	ctx.Data["whitelist_teams"] = ids(rule.WhitelistTeamIDs)
	ctx.Data["merge_whitelist_teams"] = ids(rule.MergeWhitelistTeamIDs)
	ctx.Data["approvals_whitelist_teams"] = ids(rule.ApprovalsWhitelistTeamIDs)
	ctx.Data["delete_allowlist_teams"] = ids(rule.DeleteAllowlistTeamIDs)
	ctx.Data["force_push_allowlist_teams"] = ids(rule.ForcePushAllowlistTeamIDs)
	ctx.Data["status_check_contexts"] = strings.Join(rule.StatusCheckContexts, "\n")
	if posted := repo_setting.PostedApprovalRules(ctx, ctx.FormString("rule_name")); posted != nil {
		rows = posted
	}
	ctx.Data["ApprovalRules"] = rows
	ctx.Data["MaxApprovalRules"] = git_model.MaxApprovalRules
	ctx.Data["Rule"] = rule
	ctx.HTML(http.StatusOK, tplSettingsProtectedBranch)
}

// SettingsProtectedBranchPost creates or updates an organization or project rule.
func SettingsProtectedBranchPost(ctx *context.Context) {
	f := web.GetForm(ctx).(*forms.ProtectBranchForm)
	repo_setting.ForgetPostedApprovalRules(ctx)
	org := ctx.Org.Organization
	groupID, listLink := ruleScope(ctx)
	editLink := ctx.Org.OrgLink + "/settings/branches/edit"
	if groupID != 0 {
		editLink = listLink + "/branches/edit"
	}
	if f.RuleName == "" {
		ctx.Flash.Error(ctx.Tr("repo.settings.protected_branch_required_rule_name"))
		repo_setting.KeepPostedApprovalRules(ctx, "")
		ctx.Redirect(editLink)
		return
	}

	// a rule is only ever loaded within the organization and project of the page
	rule := &git_model.ProtectedBranch{}
	if f.RuleID > 0 {
		existing, err := git_model.GetOrgProtectedBranchRuleByID(ctx, org.ID, groupID, f.RuleID)
		if err != nil {
			ctx.ServerError("GetOrgProtectedBranchRuleByID", err)
			return
		}
		if existing == nil {
			ctx.NotFound("GetOrgProtectedBranchRuleByID", nil)
			return
		}
		rule = existing
	}
	if rule.RuleName != f.RuleName {
		same, err := git_model.GetOrgProtectedBranchRuleByName(ctx, org.ID, groupID, f.RuleName)
		if err != nil {
			ctx.ServerError("GetOrgProtectedBranchRuleByName", err)
			return
		}
		if same != nil {
			ctx.Flash.Error(ctx.Tr("repo.settings.protected_branch_duplicate_rule_name"))
			ctx.Redirect(editLink + "?rule_name=" + url.QueryEscape(same.RuleName))
			return
		}
	}

	opts, errMsg := repo_setting.ProtectBranchFromForm(ctx, f, rule, org.AsUser())
	if errMsg != "" {
		ctx.Flash.Error(errMsg)
		repo_setting.KeepPostedApprovalRules(ctx, f.RuleName)
		ctx.Redirect(editLink + "?rule_name=" + url.QueryEscape(f.RuleName))
		return
	}
	rule.ApplyToSelectedRepos = f.ApplyToSelectedRepos
	var repoIDs []int64
	if strings.TrimSpace(f.SelectedRepoIDs) != "" {
		var err error
		if repoIDs, err = base.StringsToInt64s(strings.Split(f.SelectedRepoIDs, ",")); err != nil {
			ctx.Flash.Error(ctx.Tr("repo.settings.approval_rules_invalid", err.Error()))
			repo_setting.KeepPostedApprovalRules(ctx, f.RuleName)
			ctx.Redirect(editLink + "?rule_name=" + url.QueryEscape(f.RuleName))
			return
		}
	}

	err := git_model.UpdateOrgProtectBranch(ctx, org.ID, groupID, rule, opts, repoIDs)
	if errors.Is(err, util.ErrInvalidArgument) {
		ctx.Flash.Error(repo_setting.ApprovalRulesInvalid(ctx, err))
		repo_setting.KeepPostedApprovalRules(ctx, f.RuleName)
		ctx.Redirect(editLink + "?rule_name=" + url.QueryEscape(f.RuleName))
		return
	} else if errors.Is(err, util.ErrNotExist) { // the project or the rule was deleted meanwhile
		ctx.NotFound("UpdateOrgProtectBranch", err)
		return
	} else if err != nil {
		ctx.ServerError("UpdateOrgProtectBranch", err)
		return
	}
	if err := pull_service.CheckPRsForOrgRule(ctx, rule); err != nil {
		ctx.ServerError("CheckPRsForOrgRule", err)
		return
	}

	others, err := git_model.FindOtherLevelRules(ctx, org.ID, groupID)
	if err != nil {
		ctx.ServerError("FindOtherLevelRules", err)
		return
	}
	sameLevel, err := git_model.FindOrgProtectedBranchRules(ctx, org.ID, groupID)
	if err != nil {
		ctx.ServerError("FindOrgProtectedBranchRules", err)
		return
	}
	others = append(others, sameLevel...)
	repo_setting.MergeStyleWarning(ctx, rule, others)
	ctx.Flash.Success(ctx.Tr("repo.settings.update_protect_branch_success", rule.RuleName))
	ctx.Redirect(listLink)
}

// DeleteProtectedBranchRulePost deletes an organization or project rule.
func DeleteProtectedBranchRulePost(ctx *context.Context) {
	org := ctx.Org.Organization
	groupID, listLink := ruleScope(ctx)
	rule, err := git_model.GetOrgProtectedBranchRuleByID(ctx, org.ID, groupID, ctx.ParamsInt64("rule"))
	if err != nil {
		ctx.ServerError("GetOrgProtectedBranchRuleByID", err)
		return
	}
	if rule == nil {
		ctx.NotFound("GetOrgProtectedBranchRuleByID", nil)
		return
	}
	if err := git_model.DeleteOrgProtectedBranch(ctx, org.ID, groupID, rule.ID); err != nil {
		ctx.ServerError("DeleteOrgProtectedBranch", err)
		return
	}
	ctx.Flash.Success(ctx.Tr("repo.settings.remove_protected_branch_success", rule.RuleName))
	ctx.JSONRedirect(listLink)
}
