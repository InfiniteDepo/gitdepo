// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	git_model "forgejo.org/models/git"
	"forgejo.org/models/organization"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	linearglob "forgejo.org/modules/glob"
	"forgejo.org/modules/util"
	"forgejo.org/services/context"
	"forgejo.org/services/migrations"
	pull_service "forgejo.org/services/pull"

	"github.com/gobwas/glob"
)

// Branch permissions, default reviewers and required builds are views of gitdepo's branch rules (protected branches)
// of a repository or a project: a Bitbucket matcher names the rule, and every write goes through the native rule
// writers, so their checks (the default branch protection included) and the audit log apply.

// RefMatcher is Bitbucket's RestRefMatcher.
type RefMatcher struct {
	ID        string      `json:"id"`
	DisplayID string      `json:"displayId"`
	Type      MatcherType `json:"type"`
}

// MatcherType is the type of a RefMatcher.
type MatcherType struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Scope is Bitbucket's RestScope.
type Scope struct {
	ResourceID int64  `json:"resourceId"`
	Type       string `json:"type"`
}

const anyRefID = "ANY_REF_MATCHER_ID"

var anyRef = RefMatcher{ID: anyRefID, DisplayID: anyRefID, Type: MatcherType{ID: "ANY_REF", Name: "Any branch"}}

// antPattern turns a branch rule name made from a Bitbucket pattern (migrations.BitbucketGlob) back into it; ok is
// false for a glob the translation doesn't make.
func antPattern(rule string) (string, bool) {
	s := rule
	if rest, found := strings.CutPrefix(s, "{,**/}"); found {
		s = "**/" + rest
	}
	if rest, found := strings.CutSuffix(s, "{,/**}"); found {
		s = rest + "/**"
	}
	s = strings.ReplaceAll(s, "/{,**/}", "/**/")
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++
		}
		b.WriteByte(s[i])
	}
	ant := b.String()
	return ant, migrations.BitbucketGlob(ant) == rule
}

// ruleMatcher is the Bitbucket matcher of a branch rule: a branch for a plain name, else a pattern under refs/heads/
// (a glob gitdepo made itself keeps its syntax).
func ruleMatcher(rule string) RefMatcher {
	if !git_model.IsRuleNameSpecial(rule) {
		return RefMatcher{ID: "refs/heads/" + rule, DisplayID: rule, Type: MatcherType{ID: "BRANCH", Name: "Branch"}}
	}
	pattern := rule
	if ant, ok := antPattern(rule); ok {
		if !strings.ContainsAny(ant, "*?") { // a branch name with special characters
			return RefMatcher{ID: "refs/heads/" + ant, DisplayID: ant, Type: MatcherType{ID: "BRANCH", Name: "Branch"}}
		}
		pattern = ant
	}
	return RefMatcher{ID: "refs/heads/" + pattern, DisplayID: "refs/heads/" + pattern, Type: MatcherType{ID: "PATTERN", Name: "Pattern"}}
}

// ruleName is the branch rule name of a matcher of branches. Patterns must start with refs/heads/: Bitbucket matches
// any other pattern against the end of every ref, tags included, which a branch rule can't stand for. On ok false it
// has answered 400.
func ruleName(ctx *context.APIContext, field string, m *RefMatcher) (string, bool) {
	if m == nil {
		ctx.Error(http.StatusBadRequest, "", field+" is required.")
		return "", false
	}
	var name string
	switch m.Type.ID {
	case "BRANCH":
		branch := m.ID
		if strings.HasPrefix(branch, "refs/") {
			var found bool
			if branch, found = strings.CutPrefix(branch, "refs/heads/"); !found {
				branch = ""
			}
		}
		if branch == "" {
			ctx.Error(http.StatusBadRequest, "", field+": a branch matcher needs a branch (refs/heads/<name>).")
			return "", false
		}
		name = branch
		if git_model.IsRuleNameSpecial(name) {
			name = glob.QuoteMeta(name)
		}
	case "PATTERN":
		pattern, found := strings.CutPrefix(m.ID, "refs/heads/")
		if !found || pattern == "" {
			ctx.Error(http.StatusBadRequest, "", field+": gitdepo protects branches only, so a pattern must start with refs/heads/ (refs/heads/<pattern>); use protected tags for tags.")
			return "", false
		}
		if strings.HasSuffix(pattern, "/") {
			pattern += "**"
		}
		name = migrations.BitbucketGlob(pattern)
	default:
		ctx.Error(http.StatusBadRequest, "", field+": matcher type "+m.Type.ID+" is not supported by gitdepo; use BRANCH or PATTERN.")
		return "", false
	}
	if len(name) > 255 {
		ctx.Error(http.StatusBadRequest, "", field+" is too long.")
		return "", false
	}
	if _, err := linearglob.CompileExact(name, '/'); err != nil {
		ctx.Error(http.StatusBadRequest, "", field+" is not a valid pattern.")
		return "", false
	}
	return name, true
}

// ruleLevel is the repository (or, with repo nil, the project) whose branch rules a request reads and writes.
type ruleLevel struct {
	repo           *repo_model.Repository
	orgID, groupID int64
}

func levelOf(ctx *context.APIContext) ruleLevel {
	if ctx.Repo() != nil && ctx.Repo().Repository != nil {
		return ruleLevel{repo: ctx.Repo().Repository}
	}
	group := getState(ctx.Req.Context()).group
	return ruleLevel{orgID: group.OwnerID, groupID: group.ID}
}

func (l ruleLevel) scope() Scope {
	if l.repo != nil {
		return Scope{ResourceID: l.repo.ID, Type: "REPOSITORY"}
	}
	return Scope{ResourceID: l.groupID, Type: "PROJECT"}
}

func (l ruleLevel) rules(ctx *context.APIContext) (git_model.ProtectedBranchRules, error) {
	if l.repo != nil {
		return git_model.FindRepoProtectedBranchRules(ctx, l.repo.ID)
	}
	return git_model.FindOrgProtectedBranchRules(ctx, l.orgID, l.groupID)
}

func (l ruleLevel) ruleByID(ctx *context.APIContext, id int64) (*git_model.ProtectedBranch, error) {
	if id <= 0 {
		return nil, nil //nolint:nilnil // not found, as the model lookups answer; a zero ID would match any row
	}
	if l.repo != nil {
		return git_model.GetProtectedBranchRuleByID(ctx, l.repo.ID, id)
	}
	return git_model.GetOrgProtectedBranchRuleByID(ctx, l.orgID, l.groupID, id)
}

// resolve is the rule a write to the branches of a matcher (its rule name) changes; see ruleFor. On false it has
// answered.
func (l ruleLevel) resolve(ctx *context.APIContext, name string) (*git_model.ProtectedBranch, bool) {
	rules, err := l.rules(ctx)
	if err != nil {
		serverError(ctx, "rules", err)
		return nil, false
	}
	return ruleFor(ctx, rules, name)
}

// ruleFor is the rule of the level with the matcher of name, or else a new rule (ID 0). gitdepo applies only the
// first matching rule of a level to a branch, so a new rule that could match a branch another rule of the level
// (or one of pending, new rules of the same request) matches would switch one of them off for that branch: that
// answers 409 instead. On false it has answered.
func ruleFor(ctx *context.APIContext, rules git_model.ProtectedBranchRules, name string, pending ...*git_model.ProtectedBranch) (*git_model.ProtectedBranch, bool) {
	id := ruleMatcher(name).ID
	for _, r := range rules {
		if ruleMatcher(r.RuleName).ID == id {
			return r, true
		}
	}
	for _, r := range append(slices.Clone(rules), pending...) {
		if overlaps(r.RuleName, name) {
			ctx.Error(http.StatusConflict, "", fmt.Sprintf("The branch rule %q already covers branches this matcher names, and gitdepo applies only the first matching rule of a branch: use that rule's matcher (%s), or change the rules in gitdepo.", r.RuleName, ruleMatcher(r.RuleName).ID))
			return nil, false
		}
	}
	return newRule(name), true
}

// overlaps reports whether two rule names could match the same branch. Plain names match case-insensitively; for
// two globs it compares their literal beginnings and ends, so it may answer true for globs that never match the
// same branch, but never false for globs that do.
func overlaps(a, b string) bool {
	aPlain, bPlain := !git_model.IsRuleNameSpecial(a), !git_model.IsRuleNameSpecial(b)
	switch {
	case aPlain && bPlain:
		return strings.EqualFold(a, b)
	case aPlain:
		return globMatchesFold(b, a)
	case bPlain:
		return globMatchesFold(a, b)
	}
	pa, sa := literalEnds(strings.ToLower(a))
	pb, sb := literalEnds(strings.ToLower(b))
	return (strings.HasPrefix(pa, pb) || strings.HasPrefix(pb, pa)) && (strings.HasSuffix(sa, sb) || strings.HasSuffix(sb, sa))
}

// globMatchesFold reports whether the glob could match a branch a plain rule name matches (any case of it). A
// character class can't be lowercased into a class of every case (a negated one, `[!a-z]`, matches "X" but not "x"),
// so a glob with one counts as matching.
func globMatchesFold(pattern, name string) bool {
	for i := 0; i < len(pattern); i++ {
		if pattern[i] == '\\' {
			i++
		} else if pattern[i] == '[' {
			return true
		}
	}
	for _, p := range []string{pattern, strings.ToLower(pattern)} {
		g, err := linearglob.CompileExact(p, '/')
		if err != nil || g.MatchString(name) || g.MatchString(strings.ToLower(name)) {
			return true // a glob that doesn't compile can't be told apart
		}
	}
	return false
}

// literalEnds are the literal text a glob starts and ends with (escapes removed).
func literalEnds(g string) (prefix, suffix string) {
	var pre, suf strings.Builder
	literal := true
	for i := 0; i < len(g); i++ {
		c := g[i]
		if c == '\\' && i+1 < len(g) {
			i++
			c = g[i]
		} else if strings.IndexByte("*?[]{},\\", c) >= 0 {
			literal = false
			suf.Reset()
			continue
		}
		if literal {
			pre.WriteByte(c)
		}
		suf.WriteByte(c)
	}
	return pre.String(), suf.String()
}

// usableUser reports whether u (nil for a missing user) is an active individual the doer can see; anyone else is
// answered as missing.
func usableUser(ctx *context.APIContext, u *user_model.User) bool {
	return u != nil && u.IsIndividual() && u.IsActive && user_model.IsUserVisibleToViewer(ctx, u, ctx.Doer())
}

// memberOrWriter checks that a rule may name u: a user who can write the repository's code, or for a project rule a
// member of the organization. On false it has answered 400 (with label, never an ID).
func (l ruleLevel) memberOrWriter(ctx *context.APIContext, u *user_model.User, label, refusal string) bool {
	if l.repo == nil {
		member, err := organization.IsOrganizationMember(ctx, l.orgID, u.ID)
		if err != nil {
			serverError(ctx, "IsOrganizationMember", err)
			return false
		}
		if !member {
			ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("User '%s' is not a member of the organization.", label))
		}
		return member
	}
	p, err := access_model.GetUserRepoPermission(ctx, l.repo, u)
	if err != nil {
		serverError(ctx, "GetUserRepoPermission", err)
		return false
	}
	if !p.CanWrite(unit.TypeCode) {
		ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("User '%s' %s", label, refusal))
		return false
	}
	return true
}

// newRule is the rule a write makes for a branch without one: anyone who may write the code pushes, nobody deletes
// or force-pushes (every gitdepo branch rule blocks both), and it binds admins too, as Bitbucket's restrictions and
// merge checks do.
func newRule(name string) *git_model.ProtectedBranch {
	return &git_model.ProtectedBranch{RuleName: name, CanPush: true, ApplyToAdmins: true}
}

// listsOf are the allowlists of a rule as a save takes them; a save replaces the rule's lists with these.
func listsOf(rule *git_model.ProtectedBranch) git_model.WhitelistOptions {
	return git_model.WhitelistOptions{
		UserIDs: rule.WhitelistUserIDs, TeamIDs: rule.WhitelistTeamIDs, DeployKeyIDs: rule.WhitelistDeployKeyIDs,
		MergeUserIDs: rule.MergeWhitelistUserIDs, MergeTeamIDs: rule.MergeWhitelistTeamIDs,
		ApprovalsUserIDs: rule.ApprovalsWhitelistUserIDs, ApprovalsTeamIDs: rule.ApprovalsWhitelistTeamIDs,
		DeleteUserIDs: rule.DeleteAllowlistUserIDs, DeleteTeamIDs: rule.DeleteAllowlistTeamIDs, DeleteDeployKeyIDs: rule.DeleteAllowlistDeployKeyIDs,
		ForcePushUserIDs: rule.ForcePushAllowlistUserIDs, ForcePushTeamIDs: rule.ForcePushAllowlistTeamIDs, ForcePushDeployKeyIDs: rule.ForcePushAllowlistDeployKeyIDs,
	}
}

// save writes the rule (a new one with ID 0) through the native writer and checks the open pull requests it covers.
// A repository rule's save may change the default branch protection only for those who may relax it. On false it
// has answered.
func (l ruleLevel) save(ctx *context.APIContext, rule *git_model.ProtectedBranch, opts git_model.WhitelistOptions) bool {
	var err error
	if l.repo != nil {
		rule.RepoID = l.repo.ID
		if opts.RelaxDefaultBranchProtection, err = git_model.MayRelaxDefaultBranchProtection(ctx, ctx.Doer(), l.repo); err == nil {
			err = git_model.UpdateProtectBranch(ctx, l.repo, rule, opts)
		}
	} else {
		err = git_model.UpdateOrgProtectBranch(ctx, l.orgID, l.groupID, rule, opts, nil)
	}
	if err == nil {
		err = l.recheck(ctx, rule)
	}
	return ruleWriteError(ctx, err)
}

// remove deletes the rule with its approval rules; a default branch protection only for those who may relax it.
func (l ruleLevel) remove(ctx *context.APIContext, rule *git_model.ProtectedBranch) bool {
	var err error
	if l.repo != nil {
		var mayRelax bool
		if mayRelax, err = git_model.MayRelaxDefaultBranchProtection(ctx, ctx.Doer(), l.repo); err == nil {
			err = git_model.DeleteProtectedBranch(ctx, l.repo, rule.ID, mayRelax)
		}
	} else {
		err = git_model.DeleteOrgProtectedBranch(ctx, l.orgID, l.groupID, rule.ID)
	}
	if err == nil {
		err = l.recheck(ctx, rule)
	}
	return ruleWriteError(ctx, err)
}

// recheck checks the open pull requests into the branches the rule covers, as the native rule API does.
func (l ruleLevel) recheck(ctx *context.APIContext, rule *git_model.ProtectedBranch) error {
	if l.repo == nil {
		return pull_service.CheckPRsForOrgRule(ctx, rule)
	}
	branches, err := git_model.FindAllMatchedBranches(ctx, l.repo.ID, rule.RuleName)
	if err != nil {
		return err
	}
	for _, branch := range branches {
		if err := pull_service.CheckPRsForBaseBranch(ctx, l.repo, branch); err != nil {
			return err
		}
	}
	return nil
}

func ruleWriteError(ctx *context.APIContext, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, git_model.ErrRelaxDefaultBranchProtection):
		ctx.Error(http.StatusForbidden, "", err.Error())
	case isArchived(err):
		ctx.Error(http.StatusForbidden, "", "The repository is archived and read-only.")
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusBadRequest, "", err.Error())
	default:
		serverError(ctx, "branch rule", err)
	}
	return false
}

func isArchived(err error) bool {
	_, ok := errors.AsType[repo_model.ErrRepoIsArchived](err)
	return ok
}

// restrictionFields are the fields of a rule branch permissions stand for, with its identity and bookkeeping.
var restrictionFields = map[string]bool{
	"ID": true, "RepoID": true, "OrgID": true, "GroupID": true, "Repo": true, "RuleName": true, "CreatedUnix": true, "UpdatedUnix": true,
	"ApplyToAdmins": true, "DefaultBranchProtection": true,
	"CanPush": true, "EnableWhitelist": true, "WhitelistUserIDs": true, "WhitelistTeamIDs": true, "WhitelistDeployKeys": true, "WhitelistDeployKeyIDs": true,
	"EnableMergeWhitelist": true, "MergeWhitelistUserIDs": true, "MergeWhitelistTeamIDs": true,
	"DeleteAllowlistUserIDs": true, "DeleteAllowlistTeamIDs": true, "DeleteAllowlistDeployKeyIDs": true,
	"ForcePushAllowlistUserIDs": true, "ForcePushAllowlistTeamIDs": true, "ForcePushAllowlistDeployKeyIDs": true,
}

// onlyRestrictions reports whether the rule holds nothing but what branch permissions stand for: no required builds,
// approvals, approval rules or any other setting, so deleting it removes only those.
func onlyRestrictions(ctx *context.APIContext, rule *git_model.ProtectedBranch) (bool, error) {
	v := reflect.ValueOf(rule).Elem()
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
		if !f.IsExported() || restrictionFields[f.Name] {
			continue
		}
		if fv := v.Field(i); !(fv.Kind() == reflect.Slice && fv.Len() == 0) && !fv.IsZero() {
			return false, nil
		}
	}
	rules, err := git_model.GetApprovalRules(ctx, rule.ID)
	return len(rules) == 0, err
}
