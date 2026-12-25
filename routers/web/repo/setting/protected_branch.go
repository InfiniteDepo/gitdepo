// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"errors"
	"fmt"
	"html"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	actions_model "forgejo.org/models/actions"
	asymkey_model "forgejo.org/models/asymkey"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/base"
	linearglob "forgejo.org/modules/glob"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/routers/web/repo"
	"forgejo.org/services/branchworkflow"
	"forgejo.org/services/context"
	"forgejo.org/services/convert"
	"forgejo.org/services/forms"
	pull_service "forgejo.org/services/pull"
	"forgejo.org/services/repository"
)

const (
	tplProtectedBranch base.TplName = "repo/settings/protected_branch"
)

// ProtectedBranchRules render the page to protect the repository
func ProtectedBranchRules(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("repo.settings.branches")
	ctx.Data["PageIsSettingsBranches"] = true

	rules, err := git_model.FindRepoProtectedBranchRules(ctx, ctx.Repo.Repository.ID)
	if err != nil {
		ctx.ServerError("GetProtectedBranches", err)
		return
	}
	ctx.Data["ProtectedBranches"] = rules

	// the organization rules that apply to the repository, shown read-only
	applying, err := git_model.FindProtectedBranchRulesForRepo(ctx, ctx.Repo.Repository)
	if err != nil {
		ctx.ServerError("FindProtectedBranchRulesForRepo", err)
		return
	}
	ctx.Data["OrgProtectedBranches"] = slices.DeleteFunc(applying, func(rule *git_model.ProtectedBranch) bool { return rule.OrgID == 0 })

	repo.PrepareBranchList(ctx)
	if ctx.Written() {
		return
	}

	ctx.HTML(http.StatusOK, tplBranches)
}

// SettingsProtectedBranch renders the protected branch setting page
func SettingsProtectedBranch(c *context.Context) {
	ruleName := c.FormString("rule_name")
	var rule *git_model.ProtectedBranch
	if ruleName != "" {
		var err error
		rule, err = git_model.GetProtectedBranchRuleByName(c, c.Repo.Repository.ID, ruleName)
		if err != nil {
			c.ServerError("GetProtectBranchOfRepoByName", err)
			return
		}
	}

	if rule == nil {
		// No options found, create defaults.
		rule = &git_model.ProtectedBranch{}
	}

	c.Data["PageIsSettingsBranches"] = true
	c.Data["Title"] = c.Locale.TrString("repo.settings.protected_branch") + " - " + rule.RuleName

	users, err := access_model.GetRepoReaders(c, c.Repo.Repository)
	if err != nil {
		c.ServerError("Repo.Repository.GetReaders", err)
		return
	}
	c.Data["Users"] = users
	c.Data["whitelist_users"] = joinIDs(user_model.WithoutTokenIDs(rule.WhitelistUserIDs))
	c.Data["merge_whitelist_users"] = strings.Join(base.Int64sToStrings(rule.MergeWhitelistUserIDs), ",")
	c.Data["approvals_whitelist_users"] = strings.Join(base.Int64sToStrings(rule.ApprovalsWhitelistUserIDs), ",")
	deployKeys, err := getWriteDeployKeys(c)
	if err != nil {
		c.ServerError("getWriteDeployKeys", err)
		return
	}
	c.Data["DeployKeys"] = deployKeys
	tokens, err := getWriteTokens(c)
	if err != nil {
		c.ServerError("getWriteTokens", err)
		return
	}
	c.Data["AllowlistTokens"] = tokens
	// the deploy key pickers also hold the tokens, which the rule stores as their identities' user IDs
	c.Data["whitelist_deploy_key_ids"] = joinIDs(append(slices.Clone(rule.WhitelistDeployKeyIDs), user_model.TokenIDsOnly(rule.WhitelistUserIDs)...))
	c.Data["delete_allowlist_users"] = joinIDs(user_model.WithoutTokenIDs(rule.DeleteAllowlistUserIDs))
	c.Data["delete_allowlist_deploy_key_ids"] = joinIDs(append(slices.Clone(rule.DeleteAllowlistDeployKeyIDs), user_model.TokenIDsOnly(rule.DeleteAllowlistUserIDs)...))
	c.Data["force_push_allowlist_users"] = joinIDs(user_model.WithoutTokenIDs(rule.ForcePushAllowlistUserIDs))
	c.Data["force_push_allowlist_deploy_key_ids"] = joinIDs(append(slices.Clone(rule.ForcePushAllowlistDeployKeyIDs), user_model.TokenIDsOnly(rule.ForcePushAllowlistUserIDs)...))
	c.Data["status_check_contexts"] = strings.Join(rule.StatusCheckContexts, "\n")
	contexts, _ := git_model.FindRepoRecentCommitStatusContexts(c, c.Repo.Repository.ID, 7*24*time.Hour) // Find last week status check contexts
	c.Data["recent_status_checks"] = contexts

	if c.Repo.Owner.IsOrganization() {
		teams, err := organization.OrgFromUser(c.Repo.Owner).TeamsWithAccessToRepo(c, c.Repo.Repository.ID, perm.AccessModeRead)
		if err != nil {
			c.ServerError("Repo.Owner.TeamsWithAccessToRepo", err)
			return
		}
		c.Data["Teams"] = teams
		c.Data["whitelist_teams"] = strings.Join(base.Int64sToStrings(rule.WhitelistTeamIDs), ",")
		c.Data["merge_whitelist_teams"] = strings.Join(base.Int64sToStrings(rule.MergeWhitelistTeamIDs), ",")
		c.Data["approvals_whitelist_teams"] = strings.Join(base.Int64sToStrings(rule.ApprovalsWhitelistTeamIDs), ",")
		c.Data["delete_allowlist_teams"] = strings.Join(base.Int64sToStrings(rule.DeleteAllowlistTeamIDs), ",")
		c.Data["force_push_allowlist_teams"] = strings.Join(base.Int64sToStrings(rule.ForcePushAllowlistTeamIDs), ",")
	}

	// the existing approval rules; the form adds new ones in the browser
	rows := []*api.ApprovalRule{}
	if rule.ID != 0 {
		rows = convert.ToBranchProtection(c, rule, c.Repo.Repository).ApprovalRules
		report, err := pull_service.BranchRuleWarnings(c, c.Repo.Repository, rule, pull_service.NewOwnerViewer(c, c.Doer, c.Repo.Repository, true))
		if err != nil {
			c.ServerError("BranchRuleWarnings", err)
			return
		}
		c.Data["RuleReport"] = report
	}
	if posted := PostedApprovalRules(c, ruleName); posted != nil {
		rows = posted
	}
	c.Data["ApprovalRules"] = rows
	c.Data["MaxApprovalRules"] = git_model.MaxApprovalRules

	if rule.DefaultBranchProtection {
		mayRelax, err := git_model.MayRelaxDefaultBranchProtection(c, c.Doer, c.Repo.Repository)
		if err != nil {
			c.ServerError("MayRelaxDefaultBranchProtection", err)
			return
		}
		c.Data["MayRelaxDefaultBranchProtection"] = mayRelax
	}
	c.Data["Rule"] = rule
	SetMergeStyleData(c, c.Repo.Repository.MustGetUnit(c, unit.TypePullRequests).PullRequestsConfig())
	c.HTML(http.StatusOK, tplProtectedBranch)
}

// SettingsProtectedBranchPost updates the protected branch settings
func SettingsProtectedBranchPost(ctx *context.Context) {
	f := web.GetForm(ctx).(*forms.ProtectBranchForm)
	ForgetPostedApprovalRules(ctx)
	var protectBranch *git_model.ProtectedBranch
	if f.RuleName == "" {
		ctx.Flash.Error(ctx.Tr("repo.settings.protected_branch_required_rule_name"))
		KeepPostedApprovalRules(ctx, "")
		ctx.Redirect(fmt.Sprintf("%s/settings/branches/edit", ctx.Repo.RepoLink))
		return
	}

	var err error
	if f.RuleID > 0 {
		// If the RuleID isn't 0, it must be an edit operation. So we get rule by id.
		protectBranch, err = git_model.GetProtectedBranchRuleByID(ctx, ctx.Repo.Repository.ID, f.RuleID)
		if err != nil {
			ctx.ServerError("GetProtectBranchOfRepoByID", err)
			return
		}
		if protectBranch != nil && protectBranch.RuleName != f.RuleName {
			// RuleName changed. We need to check if there is a rule with the same name.
			// If a rule with the same name exists, an error should be returned.
			sameNameProtectBranch, err := git_model.GetProtectedBranchRuleByName(ctx, ctx.Repo.Repository.ID, f.RuleName)
			if err != nil {
				ctx.ServerError("GetProtectBranchOfRepoByName", err)
				return
			}
			if sameNameProtectBranch != nil {
				ctx.Flash.Error(ctx.Tr("repo.settings.protected_branch_duplicate_rule_name"))
				ctx.Redirect(fmt.Sprintf("%s/settings/branches/edit?rule_name=%s", ctx.Repo.RepoLink, protectBranch.RuleName))
				return
			}
		}
	} else {
		// Check if a rule already exists with this rulename, if so redirect to it.
		protectBranch, err = git_model.GetProtectedBranchRuleByName(ctx, ctx.Repo.Repository.ID, f.RuleName)
		if err != nil {
			ctx.ServerError("GetProtectedBranchRuleByName", err)
			return
		}
		if protectBranch != nil {
			ctx.Flash.Error(ctx.Tr("repo.settings.protected_branch_duplicate_rule_name"))
			ctx.Redirect(fmt.Sprintf("%s/settings/branches/edit?rule_name=%s", ctx.Repo.RepoLink, protectBranch.RuleName))
			return
		}
	}
	if protectBranch == nil {
		// No options found, create defaults.
		protectBranch = &git_model.ProtectedBranch{
			RepoID:   ctx.Repo.Repository.ID,
			RuleName: f.RuleName,
		}
	}

	storedName := protectBranch.RuleName // a refused change goes back to the rule as it is stored
	opts, errMsg := ProtectBranchFromForm(ctx, f, protectBranch, ctx.Repo.Owner)
	if errMsg != "" {
		ctx.Flash.Error(errMsg)
		KeepPostedApprovalRules(ctx, f.RuleName)
		ctx.Redirect(fmt.Sprintf("%s/settings/branches/edit?rule_name=%s", ctx.Repo.RepoLink, url.QueryEscape(f.RuleName)))
		return
	}
	if opts.RelaxDefaultBranchProtection, err = git_model.MayRelaxDefaultBranchProtection(ctx, ctx.Doer, ctx.Repo.Repository); err != nil {
		ctx.ServerError("MayRelaxDefaultBranchProtection", err)
		return
	}
	err = git_model.UpdateProtectBranch(ctx, ctx.Repo.Repository, protectBranch, opts)
	if errors.Is(err, git_model.ErrRelaxDefaultBranchProtection) {
		ctx.Flash.Error(ctx.Tr("repo.settings.default_branch_protection.relax_refused"))
		KeepPostedApprovalRules(ctx, storedName)
		ctx.Redirect(fmt.Sprintf("%s/settings/branches/edit?rule_name=%s", ctx.Repo.RepoLink, url.QueryEscape(storedName)))
		return
	} else if errors.Is(err, util.ErrInvalidArgument) {
		ctx.Flash.Error(ApprovalRulesInvalid(ctx, err))
		KeepPostedApprovalRules(ctx, protectBranch.RuleName)
		ctx.Redirect(fmt.Sprintf("%s/settings/branches/edit?rule_name=%s", ctx.Repo.RepoLink, url.QueryEscape(protectBranch.RuleName)))
		return
	} else if err != nil {
		ctx.ServerError("UpdateProtectBranch", err)
		return
	}

	// FIXME: since we only need to recheck files protected rules, we could improve this
	matchedBranches, err := git_model.FindAllMatchedBranches(ctx, ctx.Repo.Repository.ID, protectBranch.RuleName)
	if err != nil {
		ctx.ServerError("FindAllMatchedBranches", err)
		return
	}
	for _, branchName := range matchedBranches {
		if err = pull_service.CheckPRsForBaseBranch(ctx, ctx.Repo.Repository, branchName); err != nil {
			ctx.ServerError("CheckPRsForBaseBranch", err)
			return
		}
	}

	others, err := git_model.FindProtectedBranchRulesForRepo(ctx, ctx.Repo.Repository)
	if err != nil {
		ctx.ServerError("FindProtectedBranchRulesForRepo", err)
		return
	}
	MergeStyleWarning(ctx, protectBranch, others)
	ctx.Flash.Success(ctx.Tr("repo.settings.update_protect_branch_success", protectBranch.RuleName))
	ctx.Redirect(fmt.Sprintf("%s/settings/branches?rule_name=%s", ctx.Repo.RepoLink, protectBranch.RuleName))
}

// SetMergeStyleData sets what the merge styles part of the rule form shows; cfg is the repository's Pull requests
// setting, nil for organization and project rules.
func SetMergeStyleData(ctx *context.Context, cfg *repo_model.PullRequestsConfig) {
	type choice struct {
		Name, Label string
		Style       repo_model.MergeStyle
	}
	var choices []choice
	for _, style := range git_model.RuleMergeStyles {
		choices = append(choices, choice{string(style), repo.MergeStyleLabel(ctx, style), style})
	}
	ctx.Data["MergeStyleChoices"] = choices
	ctx.Data["MergeStyleRepoConfig"] = cfg
}

// MergeStyleWarning warns, after saving rule, about rules in others (all levels of its owner, rule included) that
// shadow or conflict with its merge styles, and about a merge queue style it doesn't allow (the save is not refused):
// styles of another level that share none with its own (such pull requests can't be merged), a same-level rule that
// matches first, so that only one of the two counts, and a merge queue style outside its list.
func MergeStyleWarning(ctx *context.Context, rule *git_model.ProtectedBranch, others []*git_model.ProtectedBranch) {
	var msgs []string
	for _, o := range git_model.MergeStyleConflicts(rule, others) {
		msgs = append(msgs, string(ctx.Tr("repo.settings.merge_styles.conflict", o.Level(), o.RuleName, strings.Join(o.AllowedMergeStyles, ", "))))
	}
	for _, pair := range git_model.MergeStyleShadowing(rule, others) {
		msgs = append(msgs, string(ctx.Tr("repo.settings.merge_styles.shadowed", pair[0].RuleName, pair[1].RuleName)))
	}
	if len(rule.AllowedMergeStyles) > 0 && rule.MergeQueueMergeStyle != "" && !slices.Contains(rule.AllowedMergeStyles, rule.MergeQueueMergeStyle) {
		msgs = append(msgs, string(ctx.Tr("repo.settings.merge_styles.queue_style", rule.MergeQueueMergeStyle)))
	}
	if len(msgs) > 0 {
		ctx.Flash.Warning(strings.Join(msgs, "<br>"))
	}
}

// ProtectBranchFromForm sets the fields of protectBranch from the form and returns its allow-lists, teams and
// approval rules looked up in owner. It returns a message instead if the form is invalid.
func ProtectBranchFromForm(ctx *context.Context, f *forms.ProtectBranchForm, protectBranch *git_model.ProtectedBranch, owner *user_model.User) (opts git_model.WhitelistOptions, errMsg template.HTML) {
	var whitelistDeployKeys []int64
	var whitelistUsers, whitelistTeams, mergeWhitelistUsers, mergeWhitelistTeams, approvalsWhitelistUsers, approvalsWhitelistTeams []int64
	protectBranch.RuleName = f.RuleName
	if f.RequiredApprovals < 0 {
		return opts, ctx.Tr("repo.settings.protected_branch_required_approvals_min")
	}

	switch f.EnablePush {
	case "all":
		protectBranch.CanPush = true
		protectBranch.EnableWhitelist = false
		protectBranch.WhitelistDeployKeys = false
	case "whitelist":
		protectBranch.CanPush = true
		protectBranch.EnableWhitelist = true
		protectBranch.WhitelistDeployKeys = f.WhitelistDeployKeys
		if strings.TrimSpace(f.WhitelistUsers) != "" {
			whitelistUsers, _ = base.StringsToInt64s(strings.Split(f.WhitelistUsers, ","))
		}
		if strings.TrimSpace(f.WhitelistTeams) != "" {
			whitelistTeams, _ = base.StringsToInt64s(strings.Split(f.WhitelistTeams, ","))
		}
		if strings.TrimSpace(f.WhitelistDeployKeyIDs) != "" {
			whitelistDeployKeys, _ = base.StringsToInt64s(strings.Split(f.WhitelistDeployKeyIDs, ","))
		}
		pushTokens, err := writeTokenIDs(ctx, whitelistDeployKeys)
		if err != nil {
			return opts, ctx.Tr("error.occurred")
		}
		whitelistUsers = append(user_model.WithoutTokenIDs(whitelistUsers), pushTokens...)
		whitelistDeployKeys = keyIDsOnly(whitelistDeployKeys)
	default:
		protectBranch.CanPush = false
		protectBranch.EnableWhitelist = false
		protectBranch.WhitelistDeployKeys = false
	}

	protectBranch.EnableMergeWhitelist = f.EnableMergeWhitelist
	if f.EnableMergeWhitelist {
		if strings.TrimSpace(f.MergeWhitelistUsers) != "" {
			mergeWhitelistUsers, _ = base.StringsToInt64s(strings.Split(f.MergeWhitelistUsers, ","))
		}
		if strings.TrimSpace(f.MergeWhitelistTeams) != "" {
			mergeWhitelistTeams, _ = base.StringsToInt64s(strings.Split(f.MergeWhitelistTeams, ","))
		}
	}

	protectBranch.EnableStatusCheck = f.EnableStatusCheck
	if f.EnableStatusCheck {
		patterns := strings.Split(strings.ReplaceAll(f.StatusCheckContexts, "\r", "\n"), "\n")
		validPatterns := make([]string, 0, len(patterns))
		for _, pattern := range patterns {
			trimmed := strings.TrimSpace(pattern)
			if trimmed == "" {
				continue
			}
			if _, err := linearglob.CompileExact(trimmed); err != nil {
				return opts, ctx.Tr("repo.settings.protect_invalid_status_check_pattern", pattern)
			}
			validPatterns = append(validPatterns, trimmed)
		}
		if len(validPatterns) == 0 {
			// if status check is enabled, patterns slice is not allowed to be empty
			return opts, ctx.Tr("repo.settings.protect_no_valid_status_check_patterns")
		}
		protectBranch.StatusCheckContexts = validPatterns
	} else {
		protectBranch.StatusCheckContexts = nil
	}

	protectBranch.RequiredApprovals = f.RequiredApprovals
	protectBranch.EnableApprovalsWhitelist = f.EnableApprovalsWhitelist
	if f.EnableApprovalsWhitelist {
		if strings.TrimSpace(f.ApprovalsWhitelistUsers) != "" {
			approvalsWhitelistUsers, _ = base.StringsToInt64s(strings.Split(f.ApprovalsWhitelistUsers, ","))
		}
		if strings.TrimSpace(f.ApprovalsWhitelistTeams) != "" {
			approvalsWhitelistTeams, _ = base.StringsToInt64s(strings.Split(f.ApprovalsWhitelistTeams, ","))
		}
	}
	protectBranch.BlockOnRejectedReviews = f.BlockOnRejectedReviews
	protectBranch.BlockOnOfficialReviewRequests = f.BlockOnOfficialReviewRequests
	protectBranch.DismissStaleApprovals = f.DismissStaleApprovals
	protectBranch.IgnoreStaleApprovals = f.IgnoreStaleApprovals
	protectBranch.IgnorePusherApprovals = f.IgnorePusherApprovals
	protectBranch.IgnoreBotApprovals = f.IgnoreBotApprovals
	protectBranch.DismissStaleApprovalsMode = f.DismissStaleApprovalsMode
	protectBranch.RequireSignedCommits = f.RequireSignedCommits
	protectBranch.ProtectedFilePatterns = f.ProtectedFilePatterns
	protectBranch.UnprotectedFilePatterns = f.UnprotectedFilePatterns
	protectBranch.BlockOnOutdatedBranch = f.BlockOnOutdatedBranch
	protectBranch.BlockOnUnresolvedConversations = f.BlockOnUnresolvedConversations
	protectBranch.IgnoreOutdatedConversations = f.IgnoreOutdatedConversations
	protectBranch.BlockOnIncompleteTasks = f.BlockOnIncompleteTasks
	protectBranch.ApplyToAdmins = f.ApplyToAdmins
	protectBranch.RequireMergeQueue = f.RequireMergeQueue
	protectBranch.MergeQueueMergeStyle = f.MergeQueueMergeStyle
	protectBranch.MergeQueueBuildConcurrency = f.MergeQueueBuildConcurrency
	protectBranch.MergeQueueMinGroupSize = f.MergeQueueMinGroupSize
	protectBranch.MergeQueueMaxGroupSize = f.MergeQueueMaxGroupSize
	protectBranch.MergeQueueWaitMinutes = f.MergeQueueWaitMinutes
	protectBranch.MergeQueueCheckTimeoutMinutes = f.MergeQueueCheckTimeoutMinutes
	protectBranch.AllowedMergeStyles = f.AllowedMergeStyles
	protectBranch.DefaultMergeStyle = f.DefaultMergeStyle
	if !git_model.IsValidDismissApprovalsMode(protectBranch.DismissStaleApprovalsMode) {
		return opts, ctx.Tr("repo.settings.dismiss_stale_approvals_mode.invalid")
	}
	if err := protectBranch.ValidateMergeStyles(); err != nil {
		return opts, ctx.Tr("repo.settings.merge_styles.invalid")
	}
	if cfgErr, ok := errors.AsType[*git_model.MergeQueueConfigError](protectBranch.ValidateMergeQueue()); ok {
		return opts, ctx.Tr("repo.settings.merge_queue.invalid." + cfgErr.Field)
	}

	approvalRules, err := approvalRulesFromForm(ctx, owner)
	if err != nil {
		return opts, ApprovalRulesInvalid(ctx, err)
	}

	deleteTokens, err := writeTokenIDs(ctx, parseIDList(f.DeleteAllowlistDeployKeyIDs))
	if err != nil {
		return opts, ctx.Tr("error.occurred")
	}
	forcePushTokens, err := writeTokenIDs(ctx, parseIDList(f.ForcePushAllowlistDeployKeyIDs))
	if err != nil {
		return opts, ctx.Tr("error.occurred")
	}

	return git_model.WhitelistOptions{
		ApprovalRules:    approvalRules,
		UserIDs:          whitelistUsers,
		TeamIDs:          whitelistTeams,
		DeployKeyIDs:     whitelistDeployKeys,
		MergeUserIDs:     mergeWhitelistUsers,
		MergeTeamIDs:     mergeWhitelistTeams,
		ApprovalsUserIDs: approvalsWhitelistUsers,
		ApprovalsTeamIDs: approvalsWhitelistTeams,

		DeleteUserIDs:         append(user_model.WithoutTokenIDs(parseIDList(f.DeleteAllowlistUsers)), deleteTokens...),
		DeleteTeamIDs:         parseIDList(f.DeleteAllowlistTeams),
		DeleteDeployKeyIDs:    keyIDsOnly(parseIDList(f.DeleteAllowlistDeployKeyIDs)),
		ForcePushUserIDs:      append(user_model.WithoutTokenIDs(parseIDList(f.ForcePushAllowlistUsers)), forcePushTokens...),
		ForcePushTeamIDs:      parseIDList(f.ForcePushAllowlistTeams),
		ForcePushDeployKeyIDs: keyIDsOnly(parseIDList(f.ForcePushAllowlistDeployKeyIDs)),
	}, ""
}

// DeleteProtectedBranchRulePost delete protected branch rule by id
func DeleteProtectedBranchRulePost(ctx *context.Context) {
	ruleID := ctx.ParamsInt64("id")
	if ruleID <= 0 {
		ctx.Flash.Error(ctx.Tr("repo.settings.remove_protected_branch_failed", fmt.Sprintf("%d", ruleID)))
		ctx.JSONRedirect(fmt.Sprintf("%s/settings/branches", ctx.Repo.RepoLink))
		return
	}

	rule, err := git_model.GetProtectedBranchRuleByID(ctx, ctx.Repo.Repository.ID, ruleID)
	if err != nil {
		ctx.Flash.Error(ctx.Tr("repo.settings.remove_protected_branch_failed", fmt.Sprintf("%d", ruleID)))
		ctx.JSONRedirect(fmt.Sprintf("%s/settings/branches", ctx.Repo.RepoLink))
		return
	}

	if rule == nil {
		ctx.Flash.Error(ctx.Tr("repo.settings.remove_protected_branch_failed", fmt.Sprintf("%d", ruleID)))
		ctx.JSONRedirect(fmt.Sprintf("%s/settings/branches", ctx.Repo.RepoLink))
		return
	}

	mayRelax, err := git_model.MayRelaxDefaultBranchProtection(ctx, ctx.Doer, ctx.Repo.Repository)
	if err != nil {
		ctx.ServerError("MayRelaxDefaultBranchProtection", err)
		return
	}
	if err := git_model.DeleteProtectedBranch(ctx, ctx.Repo.Repository, ruleID, mayRelax); errors.Is(err, git_model.ErrRelaxDefaultBranchProtection) {
		ctx.Flash.Error(ctx.Tr("repo.settings.default_branch_protection.relax_refused"))
		ctx.JSONRedirect(fmt.Sprintf("%s/settings/branches", ctx.Repo.RepoLink))
		return
	} else if err != nil {
		ctx.Flash.Error(ctx.Tr("repo.settings.remove_protected_branch_failed", rule.RuleName))
		ctx.JSONRedirect(fmt.Sprintf("%s/settings/branches", ctx.Repo.RepoLink))
		return
	}

	ctx.Flash.Success(ctx.Tr("repo.settings.remove_protected_branch_success", rule.RuleName))
	ctx.JSONRedirect(fmt.Sprintf("%s/settings/branches", ctx.Repo.RepoLink))
}

// RenameBranchPost responses for rename a branch
func RenameBranchPost(ctx *context.Context) {
	form := web.GetForm(ctx).(*forms.RenameBranchForm)

	if !ctx.Repo.CanCreateBranch() {
		ctx.NotFound("RenameBranch", nil)
		return
	}

	if ctx.HasError() {
		ctx.Flash.Error(ctx.GetErrMsg())
		ctx.Redirect(fmt.Sprintf("%s/branches", ctx.Repo.RepoLink))
		return
	}

	msg, err := repository.RenameBranch(ctx, ctx.Repo.Repository, ctx.Doer, ctx.Repo.GitRepo, form.From, form.To)
	if err != nil {
		if errors.Is(err, git_model.ErrBranchIsProtected) {
			ctx.Flash.Error(ctx.Tr("repo.settings.rename_branch_failed_protected", form.To))
			ctx.Redirect(fmt.Sprintf("%s/branches", ctx.Repo.RepoLink))
		} else if git_model.IsErrBranchAlreadyExists(err) {
			ctx.Flash.Error(ctx.Tr("repo.branch.branch_already_exists", form.To))
			ctx.Redirect(fmt.Sprintf("%s/branches", ctx.Repo.RepoLink))
		} else if git_model.IsErrBranchNameReserved(err) {
			ctx.Flash.Error(ctx.Tr("repo.branch.name_reserved", form.To))
			ctx.Redirect(fmt.Sprintf("%s/branches", ctx.Repo.RepoLink))
		} else if refused, ok := errors.AsType[branchworkflow.ErrBranchTypeRequired](err); ok {
			ctx.Flash.Error(html.EscapeString(refused.Text(ctx.Locale)))
			ctx.Redirect(fmt.Sprintf("%s/branches", ctx.Repo.RepoLink))
		} else if refused, ok := errors.AsType[actions_model.ErrRequiredWorkflowRename](err); ok {
			ctx.Flash.Error(ctx.Tr("actions.required_workflows.rename_refused", refused.Name))
			ctx.Redirect(fmt.Sprintf("%s/branches", ctx.Repo.RepoLink))
		} else {
			ctx.ServerError("RenameBranch", err)
		}
		return
	}

	if msg == "target_exist" {
		ctx.Flash.Error(ctx.Tr("repo.settings.rename_branch_failed_exist", form.To))
		ctx.Redirect(fmt.Sprintf("%s/branches", ctx.Repo.RepoLink))
		return
	}

	if msg == "from_not_exist" {
		ctx.Flash.Error(ctx.Tr("repo.settings.rename_branch_failed_not_exist", form.From))
		ctx.Redirect(fmt.Sprintf("%s/branches", ctx.Repo.RepoLink))
		return
	}

	if msg == "push_rule" {
		ctx.Flash.Error(ctx.Tr("repo.settings.push_rules.rename_branch_failed", form.To))
		ctx.Redirect(fmt.Sprintf("%s/branches", ctx.Repo.RepoLink))
		return
	}

	ctx.Flash.Success(ctx.Tr("repo.settings.rename_branch_success", form.From, form.To))
	ctx.Redirect(fmt.Sprintf("%s/branches", ctx.Repo.RepoLink))
}

// getWriteDeployKeys returns the deploy keys of the repository which have write access, and those of its owner
// organization covering it, the ones which can be selected in branch and tag protection rules. The templates only
// read KeyID and Name, so an organization key is given as a DeployKey with those.
func getWriteDeployKeys(ctx *context.Context) ([]*asymkey_model.DeployKey, error) {
	keys, err := db.Find[asymkey_model.DeployKey](ctx, asymkey_model.ListDeployKeysOptions{
		ListOptions: db.ListOptionsAll,
		RepoID:      ctx.Repo.Repository.ID,
	})
	if err != nil {
		return nil, err
	}
	keys = slices.DeleteFunc(keys, func(key *asymkey_model.DeployKey) bool { return key.IsReadOnly() })
	orgKeys, err := asymkey_model.FindOrgDeployKeysCoveringRepo(ctx, ctx.Repo.Repository)
	if err != nil {
		return nil, err
	}
	for _, k := range orgKeys {
		if !k.IsReadOnly() && !slices.ContainsFunc(keys, func(key *asymkey_model.DeployKey) bool { return key.KeyID == k.KeyID }) {
			keys = append(keys, &asymkey_model.DeployKey{KeyID: k.KeyID, Name: k.Name, Mode: k.Mode})
		}
	}
	return keys, nil
}

// allowlistToken is a token of the repository, or of its organization or project covering it, with write or admin
// permission: what branch and tag protection may allow beside deploy keys. In the deploy key pickers its value is
// its identity's user ID (negative, unlike a key ID), and the rule stores it with the users.
type allowlistToken struct {
	BotID     int64
	Name      string
	OwnerType auth_model.AccessTokenOwnerType
	Expired   bool // still listed so a stored selection shows and can be removed; an expired token is refused at push
}

// getWriteTokens returns the tokens branch and tag protection rules of the repository may allow, expired ones
// included (a revoked token is gone).
func getWriteTokens(ctx *context.Context) ([]*allowlistToken, error) {
	repo := ctx.Repo.Repository
	tokens, err := db.Find[auth_model.AccessToken](ctx, auth_model.FindOwnedAccessTokensOptions{
		ListOptions: db.ListOptionsAll, OwnerType: auth_model.AccessTokenOwnerRepo, OwnerID: repo.ID,
	})
	if err != nil {
		return nil, err
	}
	covering, err := auth_model.FindOwnedAccessTokensCoveringRepo(ctx, repo.ID, repo.OwnerID, repo.GroupID)
	if err != nil {
		return nil, err
	}
	var out []*allowlistToken
	for _, t := range append(tokens, covering...) {
		if t.Mode >= perm.AccessModeWrite && !t.IsRevoked() {
			out = append(out, &allowlistToken{BotID: user_model.AccessTokenBotID(t.ID), Name: t.Name, OwnerType: t.OwnerType, Expired: t.IsExpired()})
		}
	}
	return out, nil
}

// writeTokenIDs keeps the token identities among ids that getWriteTokens offers for the repository of the page: no
// other token can be allowed, and an organization rule (no repository, no picker) takes none.
func writeTokenIDs(ctx *context.Context, ids []int64) ([]int64, error) {
	ids = user_model.TokenIDsOnly(ids)
	if len(ids) == 0 || ctx.Repo.Repository == nil {
		return nil, nil
	}
	tokens, err := getWriteTokens(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(ids, func(id int64) bool {
		return !slices.ContainsFunc(tokens, func(t *allowlistToken) bool { return t.BotID == id })
	}), nil
}

func joinIDs(ids []int64) string {
	return strings.Join(base.Int64sToStrings(ids), ",")
}

// keyIDsOnly keeps the deploy key IDs a picker sent.
func keyIDsOnly(ids []int64) []int64 {
	return slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return id <= 0 })
}

// parseIDList parses the comma-separated IDs of a dropdown. An invalid list gives no IDs.
func parseIDList(s string) []int64 {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	ids, _ := base.StringsToInt64s(strings.Split(s, ","))
	return ids
}

// approvalRulesFromForm reads the rows approval_rule_* of the form, one value per row. A row without a name is
// dropped. nil keeps the rules, for a form that has no rows at all.
func approvalRulesFromForm(ctx *context.Context, owner *user_model.User) ([]*git_model.ApprovalRule, error) {
	rules, err := approvalRuleRowsFromForm(ctx)
	if rules == nil || err != nil {
		return nil, err
	}
	return pull_service.ApprovalRulesFromAPI(ctx, owner, rules)
}

// approvalRuleRowsFromForm returns the named rows of the form as typed (a count that is no number as 0, with an
// error), nil for a form that has no rows at all.
func approvalRuleRowsFromForm(ctx *context.Context) (rules []*api.ApprovalRule, err error) {
	form := ctx.Req.PostForm
	names, sent := form["approval_rule_name"]
	if !sent {
		return nil, nil
	}
	field := func(key string, i int) string {
		if values := form[key]; i < len(values) {
			return strings.TrimSpace(values[i])
		}
		return ""
	}
	list := func(value string) (items []string) {
		for item := range strings.SplitSeq(value, ",") {
			if item = strings.TrimSpace(item); item != "" {
				items = append(items, item)
			}
		}
		return items
	}
	rules = []*api.ApprovalRule{}
	for i, name := range names {
		if strings.TrimSpace(name) == "" {
			continue
		}
		count, parseErr := strconv.ParseInt(field("approval_rule_count", i), 10, 64)
		if parseErr != nil && err == nil {
			err = util.NewInvalidArgumentErrorf("approval rule %q needs a number of approvals", name)
		}
		rules = append(rules, &api.ApprovalRule{
			Name: name, RequiredCount: count,
			Usernames:           list(field("approval_rule_users", i)),
			Teams:               list(field("approval_rule_teams", i)),
			PathPatterns:        field("approval_rule_paths", i),
			RequireCodeOwners:   field("approval_rule_code_owners", i) == "true",
			RequestReviews:      field("approval_rule_request_reviews", i) == "true",
			SourceBranchPattern: field("approval_rule_source_branch", i),
		})
	}
	return rules, err
}

// postedApprovalRules are the approval rules of a form that failed validation, for the edit page the handler
// redirects to (Page: its path and rule name).
type postedApprovalRules struct {
	Page  string
	Rules []*api.ApprovalRule
}

const (
	postedApprovalRulesKey = "posted_approval_rules"
	// maxPostedApprovalRulesBytes bounds what a form that failed validation puts in the session
	maxPostedApprovalRulesBytes = 64 << 10
)

// ApprovalRulesInvalid is the message of an invalid approval rule that saving refused.
func ApprovalRulesInvalid(ctx *context.Context, err error) template.HTML {
	if orgErr := (git_model.ErrApprovalRuleOrganization{}); errors.As(err, &orgErr) {
		return ctx.Tr("repo.settings.approval_rule_error_organization", orgErr.Rule, orgErr.Org)
	}
	return ctx.Tr("repo.settings.approval_rules_invalid", err.Error())
}

// KeepPostedApprovalRules keeps the approval rules of the posted form for the edit page of ruleName, which the
// handler redirects to after a validation error, so that it shows them again instead of the stored ones.
func KeepPostedApprovalRules(ctx *context.Context, ruleName string) {
	rules, _ := approvalRuleRowsFromForm(ctx)
	data, ok := postedApprovalRulesData(ctx.Req.URL.Path+"?"+ruleName, rules)
	if !ok {
		return
	}
	if err := ctx.Session.Set(postedApprovalRulesKey, data); err != nil {
		log.Error("KeepPostedApprovalRules: %v", err)
	}
}

// postedApprovalRulesData returns what KeepPostedApprovalRules keeps for page: at most MaxApprovalRules rows with
// their fields cut to what a rule can hold, nothing (false) for no rows or if that is still more than
// maxPostedApprovalRulesBytes.
func postedApprovalRulesData(page string, rules []*api.ApprovalRule) (string, bool) {
	if rules == nil {
		return "", false
	}
	cut := func(s string, n int) string {
		if len(s) <= n {
			return s
		}
		return strings.ToValidUTF8(s[:n], "")
	}
	rules = rules[:min(len(rules), git_model.MaxApprovalRules)]
	for _, r := range rules {
		r.Name = cut(r.Name, 255)
		r.PathPatterns = cut(r.PathPatterns, git_model.MaxPathPatternBytes)
		r.SourceBranchPattern = cut(r.SourceBranchPattern, 255)
	}
	data, err := json.Marshal(postedApprovalRules{Page: page, Rules: rules})
	if err != nil || len(data) > maxPostedApprovalRulesBytes {
		return "", false
	}
	return string(data), true
}

// ForgetPostedApprovalRules drops the rules KeepPostedApprovalRules kept: a new submit of the form, saved or not,
// replaces them, so that the edit page never shows an older submit over the saved rules.
func ForgetPostedApprovalRules(ctx *context.Context) {
	_ = ctx.Session.Delete(postedApprovalRulesKey)
}

// PostedApprovalRules returns, once, the rules KeepPostedApprovalRules kept for this edit page and rule name, nil if
// there are none.
func PostedApprovalRules(ctx *context.Context, ruleName string) []*api.ApprovalRule {
	data, _ := ctx.Session.Get(postedApprovalRulesKey).(string)
	if data == "" {
		return nil
	}
	_ = ctx.Session.Delete(postedApprovalRulesKey)
	var posted postedApprovalRules
	if json.Unmarshal([]byte(data), &posted) != nil || posted.Page != ctx.Req.URL.Path+"?"+ruleName {
		return nil
	}
	return posted.Rules
}
