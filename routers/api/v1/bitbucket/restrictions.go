// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"slices"

	asymkey_model "forgejo.org/models/asymkey"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/services/context"
)

// Restriction types, by the digit they add to a rule's ID to make the restriction's ID.
var restrictionTypes = []string{1: "read-only", 2: "no-deletes", 3: "fast-forward-only", 4: "pull-request-only"}

// Restriction is Bitbucket's RestRefRestriction.
type Restriction struct {
	ID         int64       `json:"id"`
	Scope      Scope       `json:"scope"`
	Type       string      `json:"type"`
	Matcher    RefMatcher  `json:"matcher"`
	Users      []*User     `json:"users"`
	Groups     []string    `json:"groups"`
	AccessKeys []AccessKey `json:"accessKeys"`
}

// AccessKey is Bitbucket's RestSshAccessKey: a deploy key, by its public key ID.
type AccessKey struct {
	Key        SSHKey `json:"key"`
	Permission string `json:"permission"`
}

// SSHKey is Bitbucket's RestSshKey. Access keys carry only ID, label and text; the user key endpoints set the rest
// (toSSHKey).
type SSHKey struct {
	ID                int64  `json:"id"`
	Label             string `json:"label"`
	Text              string `json:"text"`
	AlgorithmType     string `json:"algorithmType,omitempty"`
	BitLength         int    `json:"bitLength,omitempty"`
	CreatedDate       int64  `json:"createdDate,omitempty"`
	ExpiryDays        int64  `json:"expiryDays,omitempty"`
	Fingerprint       string `json:"fingerprint,omitempty"`
	LastAuthenticated string `json:"lastAuthenticated,omitempty"`
}

// exemptions are who a restriction lets through: users, teams (Bitbucket's groups) and deploy keys by public key ID.
type exemptions struct {
	users, teams, keys []int64
}

func (e exemptions) empty() bool {
	return len(e.users)+len(e.teams)+len(e.keys) == 0
}

type restrictionView struct {
	typ  int
	rule *git_model.ProtectedBranch
	exemptions
}

// restrictionsOf are the restrictions a rule stands for. Every gitdepo rule blocks deletion and force pushes
// (no-deletes, fast-forward-only); pushes only through pull requests are pull-request-only, and read-only (no merges
// either) includes it, so a rule shows one of the two.
func restrictionsOf(rule *git_model.ProtectedBranch) []restrictionView {
	var out []restrictionView
	if rule.EnableMergeWhitelist {
		out = append(out, restrictionView{1, rule, exemptions{rule.MergeWhitelistUserIDs, rule.MergeWhitelistTeamIDs, nil}})
	} else if !rule.CanPush || rule.EnableWhitelist {
		v := restrictionView{typ: 4, rule: rule}
		if rule.CanPush {
			v.exemptions = exemptions{rule.WhitelistUserIDs, rule.WhitelistTeamIDs, rule.WhitelistDeployKeyIDs}
		}
		out = append(out, v)
	}
	return append(out,
		restrictionView{2, rule, exemptions{rule.DeleteAllowlistUserIDs, rule.DeleteAllowlistTeamIDs, rule.DeleteAllowlistDeployKeyIDs}},
		restrictionView{3, rule, exemptions{rule.ForcePushAllowlistUserIDs, rule.ForcePushAllowlistTeamIDs, rule.ForcePushAllowlistDeployKeyIDs}})
}

// toRestrictions answers the views with their users, teams and keys, each loaded once.
func toRestrictions(ctx *context.APIContext, l ruleLevel, views []restrictionView) ([]*Restriction, error) {
	var userIDs, teamIDs, keyIDs []int64
	for _, v := range views {
		userIDs, teamIDs, keyIDs = append(userIDs, v.users...), append(teamIDs, v.teams...), append(keyIDs, v.keys...)
	}
	users, err := user_model.GetUsersByIDsWithBots(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	teams := map[int64]*organization.Team{}
	if len(teamIDs) > 0 {
		if err := db.GetEngine(ctx).In("id", teamIDs).Find(&teams); err != nil {
			return nil, err
		}
	}
	keys := map[int64]*asymkey_model.PublicKey{}
	if len(keyIDs) > 0 {
		if err := db.GetEngine(ctx).In("id", keyIDs).Find(&keys); err != nil {
			return nil, err
		}
	}
	out := make([]*Restriction, 0, len(views))
	for _, v := range views {
		r := &Restriction{
			ID: v.rule.ID*10 + int64(v.typ), Scope: l.scope(), Type: restrictionTypes[v.typ], Matcher: ruleMatcher(v.rule.RuleName),
			Users: []*User{}, Groups: []string{}, AccessKeys: []AccessKey{},
		}
		for _, id := range v.users {
			if u, ok := users[id]; ok {
				r.Users = append(r.Users, toUser(ctx, u))
			}
		}
		for _, id := range v.teams {
			if t, ok := teams[id]; ok {
				r.Groups = append(r.Groups, t.Name)
			}
		}
		for _, id := range v.keys {
			if k, ok := keys[id]; ok {
				r.AccessKeys = append(r.AccessKeys, AccessKey{Key: SSHKey{ID: k.ID, Label: k.Name, Text: k.Content}, Permission: "REPO_WRITE"})
			}
		}
		out = append(out, r)
	}
	return out, nil
}

// ListRestrictions lists the restrictions of the repository's (or project's) branch rules, by rule. `type`,
// `matcherType` and `matcherId` narrow them.
func ListRestrictions(ctx *context.APIContext) {
	l := levelOf(ctx)
	if l.repo == nil && !orgWideToken(ctx) {
		return
	}
	start, limit := pageParams(ctx)
	rules, err := l.rules(ctx)
	if err != nil {
		serverError(ctx, "rules", err)
		return
	}
	typ, matcherType, matcherID := ctx.FormString("type"), ctx.FormString("matcherType"), ctx.FormString("matcherId")
	if matcherID != "" && matcherType == "" {
		ctx.Error(http.StatusBadRequest, "", "matcherId needs matcherType.")
		return
	}
	var views []restrictionView
	for _, rule := range rules {
		m := ruleMatcher(rule.RuleName)
		if matcherType != "" && (m.Type.ID != matcherType || matcherID != "" && m.ID != matcherID && m.DisplayID != matcherID) {
			continue
		}
		for _, v := range restrictionsOf(rule) {
			if typ == "" || restrictionTypes[v.typ] == typ {
				views = append(views, v)
			}
		}
	}
	views = views[min(start, len(views)):]
	views = views[:min(limit+1, len(views))]
	out, err := toRestrictions(ctx, l, views)
	if err != nil {
		serverError(ctx, "toRestrictions", err)
		return
	}
	ctx.JSON(http.StatusOK, newPage(out, start, limit))
}

// findRestriction loads the restriction of `{id}`; a missing one answers 404.
func findRestriction(ctx *context.APIContext, l ruleLevel) (restrictionView, bool) {
	id := ctx.ParamsInt64("id")
	setNotFound(ctx.Req.Context(), exNoSuchEntity, fmt.Sprintf("Restriction %s does not exist.", ctx.Params("id")))
	rule, err := l.ruleByID(ctx, id/10)
	if err != nil {
		serverError(ctx, "ruleByID", err)
		return restrictionView{}, false
	}
	if rule != nil {
		for _, v := range restrictionsOf(rule) {
			if int64(v.typ) == id%10 {
				return v, true
			}
		}
	}
	ctx.NotFound()
	return restrictionView{}, false
}

// GetRestriction answers one restriction.
func GetRestriction(ctx *context.APIContext) {
	l := levelOf(ctx)
	if l.repo == nil && !orgWideToken(ctx) {
		return
	}
	if v, ok := findRestriction(ctx, l); ok {
		answerRestrictions(ctx, l, []restrictionView{v}, false)
	}
}

func answerRestrictions(ctx *context.APIContext, l ruleLevel, views []restrictionView, list bool) {
	out, err := toRestrictions(ctx, l, views)
	if err != nil {
		serverError(ctx, "toRestrictions", err)
		return
	}
	if list {
		ctx.JSON(http.StatusOK, out)
	} else {
		ctx.JSON(http.StatusOK, out[0])
	}
}

// restrictionRequest is Bitbucket's RestRestrictionRequest; users, groups and access keys come in both of its forms.
type restrictionRequest struct {
	Type         string      `json:"type"`
	Matcher      *RefMatcher `json:"matcher"`
	Users        []any       `json:"users"`
	UserSlugs    []string    `json:"userSlugs"`
	Groups       []string    `json:"groups"`
	GroupNames   []string    `json:"groupNames"`
	AccessKeyIDs []int64     `json:"accessKeyIds"`
	AccessKeys   []struct {
		Key struct {
			ID int64 `json:"id"`
		} `json:"key"`
	} `json:"accessKeys"`
}

// maxBulkRestrictions caps the restrictions of one request.
const maxBulkRestrictions = 100

// plannedRestriction is a checked request: the rule name, the type and who it lets through.
type plannedRestriction struct {
	name string
	typ  int
	exemptions
}

// CreateRestrictions creates restrictions: one (a JSON object) or several (a JSON list, as
// application/vnd.atl.bitbucket.bulk+json sends them). A restriction of the same type and matcher is replaced. Every
// request is checked before the first is applied; they are applied in order, and the first refused one stops it.
func CreateRestrictions(ctx *context.APIContext) {
	l := levelOf(ctx)
	if l.repo == nil && !orgWideToken(ctx) {
		return
	}
	body, err := io.ReadAll(io.LimitReader(ctx.Req.Body, 64<<10))
	if err != nil {
		ctx.Error(http.StatusBadRequest, "", "The request body could not be read.")
		return
	}
	body = bytes.TrimSpace(body)
	var reqs []restrictionRequest
	bulk := len(body) > 0 && body[0] == '['
	if bulk {
		err = json.Unmarshal(body, &reqs)
	} else {
		reqs = make([]restrictionRequest, 1)
		err = json.Unmarshal(body, &reqs[0])
	}
	if err != nil {
		ctx.Error(http.StatusBadRequest, "", "The request body is not valid JSON for this endpoint.")
		return
	}
	if len(reqs) == 0 || len(reqs) > maxBulkRestrictions {
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("Send between 1 and %d restrictions.", maxBulkRestrictions))
		return
	}
	plans := make([]plannedRestriction, 0, len(reqs))
	for _, req := range reqs {
		p, ok := planRestriction(ctx, l, &req)
		if !ok {
			return
		}
		plans = append(plans, p)
	}
	staged, targets, ok := stageRestrictions(ctx, l, plans)
	if !ok {
		return
	}
	for _, r := range staged {
		if !l.save(ctx, r.rule, r.opts) {
			return
		}
	}
	views := make([]restrictionView, 0, len(plans))
	for i, p := range plans {
		rule, err := l.ruleByID(ctx, targets[i].rule.ID)
		if err != nil || rule == nil {
			serverError(ctx, "ruleByID", fmt.Errorf("rule %q after save: %w", p.name, err))
			return
		}
		v := slices.IndexFunc(restrictionsOf(rule), func(v restrictionView) bool { return v.typ == p.typ })
		if v < 0 {
			serverError(ctx, "restrictionsOf", fmt.Errorf("rule %q lacks the restriction it was given", p.name))
			return
		}
		views = append(views, restrictionsOf(rule)[v])
	}
	answerRestrictions(ctx, l, views, bulk)
}

// stagedRule is a rule a create changes, with the allowlists its save takes and the rule as stored (nil for a new
// one).
type stagedRule struct {
	rule, stored *git_model.ProtectedBranch
	opts         git_model.WhitelistOptions
}

// stageRestrictions applies every planned restriction to a copy of its branch's rule, in order, and checks the result
// as a whole (conflicts, overlapping rules, the default branch protection) before anything is saved. It returns the
// rules to save, in order, and the rule of each plan. On false it has answered.
func stageRestrictions(ctx *context.APIContext, l ruleLevel, plans []plannedRestriction) ([]*stagedRule, []*stagedRule, bool) {
	rules, err := l.rules(ctx)
	if err != nil {
		serverError(ctx, "rules", err)
		return nil, nil, false
	}
	var staged []*stagedRule
	targets := make([]*stagedRule, len(plans))
	for i, p := range plans {
		id := ruleMatcher(p.name).ID
		at := slices.IndexFunc(staged, func(r *stagedRule) bool { return ruleMatcher(r.rule.RuleName).ID == id })
		if at < 0 {
			var pending []*git_model.ProtectedBranch
			for _, r := range staged {
				if r.stored == nil {
					pending = append(pending, r.rule)
				}
			}
			rule, ok := ruleFor(ctx, rules, p.name, pending...)
			if !ok {
				return nil, nil, false
			}
			r := &stagedRule{opts: listsOf(rule)}
			if rule.ID != 0 {
				stored := *rule
				r.stored = &stored
				copied := *rule
				rule = &copied
			}
			r.rule = rule
			staged = append(staged, r)
			at = len(staged) - 1
		}
		if !stageRestriction(ctx, staged[at], p) {
			return nil, nil, false
		}
		targets[i] = staged[at]
	}
	if l.repo != nil {
		mayRelax, err := git_model.MayRelaxDefaultBranchProtection(ctx, ctx.Doer(), l.repo)
		if err != nil {
			serverError(ctx, "MayRelaxDefaultBranchProtection", err)
			return nil, nil, false
		}
		for _, r := range staged {
			if r.stored != nil && r.stored.DefaultBranchProtection && !mayRelax && git_model.ChangesDefaultProtection(r.stored, withLists(r.rule, r.opts)) {
				ruleWriteError(ctx, git_model.ErrRelaxDefaultBranchProtection)
				return nil, nil, false
			}
		}
	}
	return staged, targets, true
}

// withLists is a copy of the rule holding the allowlists a save with opts gives it.
func withLists(rule *git_model.ProtectedBranch, opts git_model.WhitelistOptions) *git_model.ProtectedBranch {
	r := *rule
	r.WhitelistUserIDs, r.WhitelistTeamIDs, r.WhitelistDeployKeyIDs = opts.UserIDs, opts.TeamIDs, opts.DeployKeyIDs
	r.DeleteAllowlistUserIDs, r.DeleteAllowlistTeamIDs, r.DeleteAllowlistDeployKeyIDs = opts.DeleteUserIDs, opts.DeleteTeamIDs, opts.DeleteDeployKeyIDs
	r.ForcePushAllowlistUserIDs, r.ForcePushAllowlistTeamIDs, r.ForcePushAllowlistDeployKeyIDs = opts.ForcePushUserIDs, opts.ForcePushTeamIDs, opts.ForcePushDeployKeyIDs
	return &r
}

func planRestriction(ctx *context.APIContext, l ruleLevel, req *restrictionRequest) (plannedRestriction, bool) {
	p := plannedRestriction{typ: slices.Index(restrictionTypes, req.Type)}
	if p.typ <= 0 {
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("Restriction type %q is not supported by gitdepo; use read-only, no-deletes, fast-forward-only or pull-request-only.", req.Type))
		return p, false
	}
	var ok bool
	if p.name, ok = ruleName(ctx, "matcher", req.Matcher); !ok {
		return p, false
	}
	names := slices.Clone(req.UserSlugs)
	for _, u := range req.Users {
		var name string
		switch u := u.(type) {
		case string:
			name = u
		case map[string]any:
			name, _ = u["slug"].(string)
			if name == "" {
				name, _ = u["name"].(string)
			}
		}
		if name == "" {
			ctx.Error(http.StatusBadRequest, "", "users must be user names.")
			return p, false
		}
		names = append(names, name)
	}
	if p.users, ok = exemptUsers(ctx, l, names); !ok {
		return p, false
	}
	if p.teams, ok = exemptTeams(ctx, l, append(slices.Clone(req.Groups), req.GroupNames...)); !ok {
		return p, false
	}
	keys := slices.Clone(req.AccessKeyIDs)
	for _, k := range req.AccessKeys {
		keys = append(keys, k.Key.ID)
	}
	if p.keys, ok = exemptKeys(ctx, l, keys); !ok {
		return p, false
	}
	if p.typ == 1 && len(p.keys) > 0 {
		ctx.Error(http.StatusBadRequest, "", "A read-only branch can't let access keys through: they push, but never merge pull requests.")
		return p, false
	}
	return p, true
}

// exemptUsers loads the users a rule may let through: active individuals who can write the repository's code (or,
// for a project rule, members of the organization, which the rule writer checks).
func exemptUsers(ctx *context.APIContext, l ruleLevel, names []string) ([]int64, bool) {
	ids := make([]int64, 0, len(names))
	for _, name := range names {
		u, err := user_model.GetUserByName(ctx, name)
		if err != nil && !user_model.IsErrUserNotExist(err) {
			serverError(ctx, "GetUserByName", err)
			return nil, false
		}
		if !usableUser(ctx, u) {
			ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("No such user '%s'.", name))
			return nil, false
		}
		if !l.memberOrWriter(ctx, u, name, "can't write to the repository.") {
			return nil, false
		}
		if !slices.Contains(ids, u.ID) {
			ids = append(ids, u.ID)
		}
	}
	return ids, true
}

// exemptTeams loads the teams named as Bitbucket groups: teams of the organization (that can access the repository,
// for a repository rule).
func exemptTeams(ctx *context.APIContext, l ruleLevel, names []string) ([]int64, bool) {
	orgID := l.orgID
	var access []*organization.Team
	if l.repo != nil && len(names) > 0 {
		orgID = l.repo.OwnerID
		var err error
		if access, err = organization.GetTeamsWithAccessToRepo(ctx, orgID, l.repo.ID, perm.AccessModeRead); err != nil {
			serverError(ctx, "GetTeamsWithAccessToRepo", err)
			return nil, false
		}
	}
	ids := make([]int64, 0, len(names))
	for _, name := range names {
		t, err := organization.GetTeam(ctx, orgID, name)
		if organization.IsErrTeamNotExist(err) {
			ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("No such group '%s': groups are teams of the organization.", name))
			return nil, false
		} else if err != nil {
			serverError(ctx, "GetTeam", err)
			return nil, false
		}
		if l.repo != nil && !slices.ContainsFunc(access, func(a *organization.Team) bool { return a.ID == t.ID }) {
			ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("Group '%s' has no access to the repository.", name))
			return nil, false
		}
		if !slices.Contains(ids, t.ID) {
			ids = append(ids, t.ID)
		}
	}
	return ids, true
}

// exemptKeys checks the access keys: deploy keys that can write the repository, by public key ID. A project rule
// can't hold keys.
func exemptKeys(ctx *context.APIContext, l ruleLevel, keys []int64) ([]int64, bool) {
	if len(keys) == 0 {
		return nil, true
	}
	if l.repo == nil {
		ctx.Error(http.StatusBadRequest, "", "Project restrictions can't let access keys through in gitdepo; add them to the repository's restriction.")
		return nil, false
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	writing, err := git_model.FilterWriteDeployKeyIDs(ctx, l.repo, keys)
	if err != nil {
		serverError(ctx, "FilterWriteDeployKeyIDs", err)
		return nil, false
	}
	for _, k := range keys {
		if !slices.Contains(writing, k) {
			ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("Access key %d is not a key that can write to the repository.", k))
			return nil, false
		}
	}
	return keys, true
}

// setPush restricts pushes to the exemptions; nobody pushes without any (CanPush off, as the default branch
// protection has it).
func setPush(rule *git_model.ProtectedBranch, opts *git_model.WhitelistOptions, e exemptions) {
	rule.WhitelistDeployKeys = false
	if e.empty() {
		rule.CanPush, rule.EnableWhitelist = false, false
	} else {
		rule.CanPush, rule.EnableWhitelist = true, true
	}
	opts.UserIDs, opts.TeamIDs, opts.DeployKeyIDs = e.users, e.teams, e.keys
}

// stageRestriction applies one checked restriction to a staged rule. On false it has answered.
func stageRestriction(ctx *context.APIContext, r *stagedRule, p plannedRestriction) bool {
	rule, opts := r.rule, &r.opts
	switch p.typ {
	case 1: // read-only: no pushes and no merges but by the exemptions
		rule.EnableMergeWhitelist = true
		opts.MergeUserIDs, opts.MergeTeamIDs = p.users, p.teams
		setPush(rule, opts, p.exemptions)
	case 4: // pull-request-only
		if rule.EnableMergeWhitelist {
			ctx.Error(http.StatusConflict, "", "The branch is read-only, which already allows changes only through pull requests; delete the read-only restriction first.")
			return false
		}
		setPush(rule, opts, p.exemptions)
	case 2: // no-deletes
		opts.DeleteUserIDs, opts.DeleteTeamIDs, opts.DeleteDeployKeyIDs = p.users, p.teams, p.keys
	case 3: // fast-forward-only
		opts.ForcePushUserIDs, opts.ForcePushTeamIDs, opts.ForcePushDeployKeyIDs = p.users, p.teams, p.keys
	}
	return true
}

// DeleteRestriction deletes a restriction. read-only and pull-request-only let pushes (and merges) through again.
// Every gitdepo rule blocks deletion and force pushes, so no-deletes and fast-forward-only go only with the whole
// rule: once no read-only or pull-request-only restriction is left and the rule holds nothing else (required builds,
// default reviewers, other settings), deleting either deletes the rule, else it answers 409.
func DeleteRestriction(ctx *context.APIContext) {
	l := levelOf(ctx)
	if l.repo == nil && !orgWideToken(ctx) {
		return
	}
	v, ok := findRestriction(ctx, l)
	if !ok {
		return
	}
	rule := v.rule
	opts := listsOf(rule)
	switch v.typ {
	case 1:
		rule.EnableMergeWhitelist = false
		opts.MergeUserIDs, opts.MergeTeamIDs = nil, nil
		if rule.DefaultBranchProtection {
			// the push settings of the default branch protection change only for those who may relax it: anyone
			// else lifts the merge restriction alone, leaving the branch pull-request-only
			mayRelax, err := git_model.MayRelaxDefaultBranchProtection(ctx, ctx.Doer(), l.repo)
			if err != nil {
				serverError(ctx, "MayRelaxDefaultBranchProtection", err)
				return
			}
			if !mayRelax {
				break
			}
		}
		fallthrough
	case 4:
		rule.CanPush, rule.EnableWhitelist, rule.WhitelistDeployKeys = true, false, false
		opts.UserIDs, opts.TeamIDs, opts.DeployKeyIDs = nil, nil, nil
	default:
		if first := restrictionsOf(rule)[0].typ; first == 1 || first == 4 {
			ctx.Error(http.StatusConflict, "", "gitdepo always blocks deleting and force pushing a protected branch: delete the branch's read-only or pull-request-only restriction first.")
			return
		}
		only, err := onlyRestrictions(ctx, rule)
		if err != nil {
			serverError(ctx, "onlyRestrictions", err)
			return
		}
		if !only {
			ctx.Error(http.StatusConflict, "", "gitdepo always blocks deleting and force pushing a protected branch, and this branch's rule also holds required builds, default reviewers or other settings: change it in gitdepo.")
			return
		}
		if l.remove(ctx, rule) {
			ctx.Status(http.StatusNoContent)
		}
		return
	}
	if l.save(ctx, rule, opts) {
		ctx.Status(http.StatusNoContent)
	}
}
