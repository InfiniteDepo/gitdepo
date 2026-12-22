// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	access_model "forgejo.org/models/perm/access"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/services/context"

	"github.com/gobwas/glob"
)

// Default reviewers are approval rules of a branch rule that request reviews (ApprovalRule.RequestReviews), named
// "Default reviewers[ n]"; the condition's ID is the approval rule's. Required builds are the required status checks of
// a branch rule; the condition's ID is the rule's.

// ReviewerCondition is Bitbucket's RestPullRequestCondition.
type ReviewerCondition struct {
	ID                int64      `json:"id"`
	Scope             Scope      `json:"scope"`
	SourceRefMatcher  RefMatcher `json:"sourceRefMatcher"`
	TargetRefMatcher  RefMatcher `json:"targetRefMatcher"`
	Reviewers         []*User    `json:"reviewers"`
	ReviewerGroups    []any      `json:"reviewerGroups"`
	RequiredApprovals int64      `json:"requiredApprovals"`
}

// reviewerRequest is Bitbucket's RestDefaultReviewersRequest; the matchers are also read under the names a condition
// answers them with.
type reviewerRequest struct {
	SourceMatcher     *RefMatcher `json:"sourceMatcher"`
	TargetMatcher     *RefMatcher `json:"targetMatcher"`
	SourceRefMatcher  *RefMatcher `json:"sourceRefMatcher"`
	TargetRefMatcher  *RefMatcher `json:"targetRefMatcher"`
	Reviewers         []userRef   `json:"reviewers"`
	ReviewerGroups    []any       `json:"reviewerGroups"`
	RequiredApprovals *int64      `json:"requiredApprovals"`
}

// userRef names a user by ID or by name (or slug).
type userRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Slug string `json:"slug"`
}

const defaultReviewersName = "Default reviewers"

// isReviewerCondition reports whether an approval rule is a default reviewer condition Bitbucket can show: it
// requests reviews of users, with no paths, teams or code owners.
func isReviewerCondition(r *git_model.ApprovalRule) bool {
	return r.RequestReviews && r.PathPatterns == "" && !r.RequireCodeOwners && len(r.TeamIDs) == 0 && len(r.UserIDs) > 0
}

type reviewerView struct {
	rule     *git_model.ProtectedBranch
	approval *git_model.ApprovalRule
	all      []*git_model.ApprovalRule // every approval rule of the branch rule
}

// reviewerViews are the default reviewer conditions of the level, by rule and then approval rule.
func reviewerViews(ctx *context.APIContext, l ruleLevel) ([]reviewerView, error) {
	rules, err := l.rules(ctx)
	if err != nil || len(rules) == 0 {
		return nil, err
	}
	ids := make([]int64, 0, len(rules))
	for _, r := range rules {
		ids = append(ids, r.ID)
	}
	var approvals []*git_model.ApprovalRule
	if err := db.GetEngine(ctx).In("protected_branch_id", ids).OrderBy("id").Find(&approvals); err != nil {
		return nil, err
	}
	var out []reviewerView
	for _, rule := range rules {
		var all []*git_model.ApprovalRule
		for _, a := range approvals {
			if a.ProtectedBranchID == rule.ID {
				all = append(all, a)
			}
		}
		for _, a := range all {
			if isReviewerCondition(a) {
				out = append(out, reviewerView{rule, a, all})
			}
		}
	}
	return out, nil
}

func toReviewerConditions(ctx *context.APIContext, l ruleLevel, views []reviewerView) ([]*ReviewerCondition, error) {
	var ids []int64
	for _, v := range views {
		ids = append(ids, v.approval.UserIDs...)
	}
	users, err := user_model.GetUsersByIDsWithBots(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]*ReviewerCondition, 0, len(views))
	for _, v := range views {
		c := &ReviewerCondition{
			ID: v.approval.ID, Scope: l.scope(), SourceRefMatcher: anyRef, TargetRefMatcher: ruleMatcher(v.rule.RuleName),
			Reviewers: []*User{}, ReviewerGroups: []any{}, RequiredApprovals: v.approval.RequiredCount,
		}
		if v.approval.SourceBranchPattern != "" {
			c.SourceRefMatcher = ruleMatcher(v.approval.SourceBranchPattern)
		}
		for _, id := range v.approval.UserIDs {
			if u, ok := users[id]; ok {
				c.Reviewers = append(c.Reviewers, toUser(ctx, u))
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// ListReviewerConditions lists the default reviewer conditions (a plain list, as Bitbucket answers it).
func ListReviewerConditions(ctx *context.APIContext) {
	l := levelOf(ctx)
	if l.repo == nil && !orgWideToken(ctx) {
		return
	}
	views, err := reviewerViews(ctx, l)
	if err != nil {
		serverError(ctx, "reviewerViews", err)
		return
	}
	out, err := toReviewerConditions(ctx, l, views)
	if err != nil {
		serverError(ctx, "toReviewerConditions", err)
		return
	}
	ctx.JSON(http.StatusOK, out)
}

// plannedReviewers is a checked default reviewer request.
type plannedReviewers struct {
	target, source string
	users          []int64
	required       int64
}

func planReviewers(ctx *context.APIContext, l ruleLevel) (plannedReviewers, bool) {
	var req reviewerRequest
	var p plannedReviewers
	if !readJSON(ctx, &req) {
		return p, false
	}
	if len(req.ReviewerGroups) > 0 {
		ctx.Error(http.StatusBadRequest, "", "reviewerGroups are not supported by gitdepo; name the reviewers.")
		return p, false
	}
	var ok bool
	if p.target, ok = ruleName(ctx, "targetMatcher", cmpMatcher(req.TargetMatcher, req.TargetRefMatcher)); !ok {
		return p, false
	}
	if source := cmpMatcher(req.SourceMatcher, req.SourceRefMatcher); source != nil && source.Type.ID != "ANY_REF" {
		if p.source, ok = ruleName(ctx, "sourceMatcher", source); !ok {
			return p, false
		}
	}
	if len(req.Reviewers) == 0 || len(req.Reviewers) > 100 {
		ctx.Error(http.StatusBadRequest, "", "Name between 1 and 100 reviewers.")
		return p, false
	}
	if p.users, ok = reviewerUsers(ctx, l, req.Reviewers); !ok {
		return p, false
	}
	if req.RequiredApprovals != nil {
		p.required = *req.RequiredApprovals
	}
	if p.required < 0 || p.required > int64(len(p.users)) {
		ctx.Error(http.StatusBadRequest, "", "requiredApprovals must be between 0 and the number of reviewers.")
		return p, false
	}
	return p, true
}

func cmpMatcher(a, b *RefMatcher) *RefMatcher {
	if a != nil {
		return a
	}
	return b
}

// reviewerUsers loads the reviewers: active individuals who can write the repository's code (members of the
// organization for a project, which the rule writer checks), as gitdepo's approval rules hold them.
func reviewerUsers(ctx *context.APIContext, l ruleLevel, refs []userRef) ([]int64, bool) {
	ids := make([]int64, 0, len(refs))
	for _, ref := range refs {
		var u *user_model.User
		var err error
		label := cmpString(ref.Slug, ref.Name)
		if ref.ID != 0 {
			label = strconv.FormatInt(ref.ID, 10)
			u, err = user_model.GetUserByID(ctx, ref.ID)
		} else {
			u, err = user_model.GetUserByName(ctx, label)
		}
		if user_model.IsErrUserNotExist(err) || err == nil && (!u.IsIndividual() || !u.IsActive) {
			ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("No such user '%s'.", label))
			return nil, false
		} else if err != nil {
			serverError(ctx, "GetUser", err)
			return nil, false
		}
		if l.repo != nil {
			p, err := access_model.GetUserRepoPermission(ctx, l.repo, u)
			if err != nil {
				serverError(ctx, "GetUserRepoPermission", err)
				return nil, false
			}
			if !p.CanWrite(unit.TypeCode) {
				ctx.Error(http.StatusBadRequest, "", fmt.Sprintf("User '%s' can't write to the repository, so can't review its pull requests in gitdepo.", u.Name))
				return nil, false
			}
		}
		if !slices.Contains(ids, u.ID) {
			ids = append(ids, u.ID)
		}
	}
	return ids, true
}

func cmpString(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// reviewerName is a name no other approval rule of the list has.
func reviewerName(rules []*git_model.ApprovalRule) string {
	for n := 1; ; n++ {
		name := defaultReviewersName
		if n > 1 {
			name += " " + strconv.Itoa(n)
		}
		if !slices.ContainsFunc(rules, func(r *git_model.ApprovalRule) bool { return strings.EqualFold(r.Name, name) }) {
			return name
		}
	}
}

// addReviewers adds the condition to its target's rule (making the rule if there is none) and returns the new
// approval rule's ID.
func addReviewers(ctx *context.APIContext, l ruleLevel, p plannedReviewers) (int64, bool) {
	rule, err := l.ruleByName(ctx, p.target)
	if err != nil {
		serverError(ctx, "ruleByName", err)
		return 0, false
	}
	var approvals []*git_model.ApprovalRule
	if rule == nil {
		rule = newRule(p.target)
	} else if approvals, err = git_model.GetApprovalRules(ctx, rule.ID); err != nil {
		serverError(ctx, "GetApprovalRules", err)
		return 0, false
	}
	name := reviewerName(approvals)
	opts := listsOf(rule)
	opts.ApprovalRules = append(slices.Clip(approvals), &git_model.ApprovalRule{
		Name: name, RequiredCount: p.required, UserIDs: p.users, RequestReviews: true, SourceBranchPattern: p.source,
	})
	if !l.save(ctx, rule, opts) {
		return 0, false
	}
	approvals, err = git_model.GetApprovalRules(ctx, rule.ID)
	if err != nil {
		serverError(ctx, "GetApprovalRules", err)
		return 0, false
	}
	for _, a := range approvals {
		if a.Name == name {
			return a.ID, true
		}
	}
	serverError(ctx, "addReviewers", fmt.Errorf("approval rule %q not saved", name))
	return 0, false
}

// setApprovals replaces the approval rules of a rule.
func setApprovals(ctx *context.APIContext, l ruleLevel, rule *git_model.ProtectedBranch, approvals []*git_model.ApprovalRule) bool {
	opts := listsOf(rule)
	opts.ApprovalRules = approvals
	if opts.ApprovalRules == nil {
		opts.ApprovalRules = []*git_model.ApprovalRule{}
	}
	return l.save(ctx, rule, opts)
}

func answerReviewerCondition(ctx *context.APIContext, l ruleLevel, id int64) {
	views, err := reviewerViews(ctx, l)
	if err != nil {
		serverError(ctx, "reviewerViews", err)
		return
	}
	for _, v := range views {
		if v.approval.ID == id {
			out, err := toReviewerConditions(ctx, l, []reviewerView{v})
			if err != nil {
				serverError(ctx, "toReviewerConditions", err)
				return
			}
			ctx.JSON(http.StatusOK, out[0])
			return
		}
	}
	serverError(ctx, "answerReviewerCondition", fmt.Errorf("condition %d not found after save", id))
}

// CreateReviewerCondition creates a default reviewer condition: an approval rule of the target branch's rule that
// asks the reviewers for a review and needs requiredApprovals of them.
func CreateReviewerCondition(ctx *context.APIContext) {
	l := levelOf(ctx)
	if l.repo == nil && !orgWideToken(ctx) {
		return
	}
	p, ok := planReviewers(ctx, l)
	if !ok {
		return
	}
	if id, ok := addReviewers(ctx, l, p); ok {
		answerReviewerCondition(ctx, l, id)
	}
}

// findReviewerCondition loads the condition of `{id}`; a missing one answers 404.
func findReviewerCondition(ctx *context.APIContext, l ruleLevel) (reviewerView, bool) {
	setNotFound(ctx.Req.Context(), exNoSuchEntity, fmt.Sprintf("Default reviewer condition %s does not exist.", ctx.Params("id")))
	views, err := reviewerViews(ctx, l)
	if err != nil {
		serverError(ctx, "reviewerViews", err)
		return reviewerView{}, false
	}
	id := ctx.ParamsInt64("id")
	for _, v := range views {
		if v.approval.ID == id {
			return v, true
		}
	}
	ctx.NotFound()
	return reviewerView{}, false
}

// without is the approval rules but one.
func without(rules []*git_model.ApprovalRule, id int64) []*git_model.ApprovalRule {
	return slices.DeleteFunc(slices.Clone(rules), func(r *git_model.ApprovalRule) bool { return r.ID == id })
}

// UpdateReviewerCondition changes a default reviewer condition. A new target branch moves it to that branch's rule,
// which gives it a new ID.
func UpdateReviewerCondition(ctx *context.APIContext) {
	l := levelOf(ctx)
	if l.repo == nil && !orgWideToken(ctx) {
		return
	}
	v, ok := findReviewerCondition(ctx, l)
	if !ok {
		return
	}
	p, ok := planReviewers(ctx, l)
	if !ok {
		return
	}
	if p.target != v.rule.RuleName {
		// the new one first: in between, both ask for reviews
		id, ok := addReviewers(ctx, l, p)
		if ok && setApprovals(ctx, l, v.rule, without(v.all, v.approval.ID)) {
			answerReviewerCondition(ctx, l, id)
		}
		return
	}
	a := *v.approval
	a.RequiredCount, a.UserIDs, a.SourceBranchPattern = p.required, p.users, p.source
	approvals := slices.Clone(v.all)
	approvals[slices.Index(approvals, v.approval)] = &a
	if setApprovals(ctx, l, v.rule, approvals) {
		answerReviewerCondition(ctx, l, a.ID)
	}
}

// DeleteReviewerCondition deletes a default reviewer condition; the branch's rule stays.
func DeleteReviewerCondition(ctx *context.APIContext) {
	l := levelOf(ctx)
	if l.repo == nil && !orgWideToken(ctx) {
		return
	}
	v, ok := findReviewerCondition(ctx, l)
	if ok && setApprovals(ctx, l, v.rule, without(v.all, v.approval.ID)) {
		ctx.Status(http.StatusNoContent)
	}
}

// RequiredBuildCondition is Bitbucket's RestRequiredBuildCondition.
type RequiredBuildCondition struct {
	ID                     int64       `json:"id"`
	BuildParentKeys        []string    `json:"buildParentKeys"`
	RefMatcher             RefMatcher  `json:"refMatcher"`
	ExemptRefMatcher       *RefMatcher `json:"exemptRefMatcher,omitempty"`
	RequiredForMergeQueue  bool        `json:"requiredForMergeQueue"`
	RequiredForPullRequest bool        `json:"requiredForPullRequest"`
}

type requiredBuildRequest struct {
	BuildParentKeys        []string    `json:"buildParentKeys"`
	RefMatcher             *RefMatcher `json:"refMatcher"`
	ExemptRefMatcher       *RefMatcher `json:"exemptRefMatcher"`
	RequiredForMergeQueue  *bool       `json:"requiredForMergeQueue"`
	RequiredForPullRequest *bool       `json:"requiredForPullRequest"`
}

// buildKey is the build key of a status check context: the context is the key with glob characters quoted, so it
// matches only that key; another glob gitdepo made shows as it is.
func buildKey(context string) string {
	var b strings.Builder
	for i := 0; i < len(context); i++ {
		if context[i] == '\\' && i+1 < len(context) {
			i++
		}
		b.WriteByte(context[i])
	}
	if key := b.String(); glob.QuoteMeta(key) == context {
		return key
	}
	return context
}

func toRequiredBuild(rule *git_model.ProtectedBranch) *RequiredBuildCondition {
	c := &RequiredBuildCondition{ID: rule.ID, BuildParentKeys: []string{}, RefMatcher: ruleMatcher(rule.RuleName), RequiredForMergeQueue: true, RequiredForPullRequest: true}
	for _, ctx := range rule.StatusCheckContexts {
		c.BuildParentKeys = append(c.BuildParentKeys, buildKey(ctx))
	}
	return c
}

// ListRequiredBuilds lists the required builds conditions: the repository's branch rules with required status
// checks.
func ListRequiredBuilds(ctx *context.APIContext) {
	start, limit := pageParams(ctx)
	rules, err := levelOf(ctx).rules(ctx)
	if err != nil {
		serverError(ctx, "rules", err)
		return
	}
	out := []*RequiredBuildCondition{}
	for _, rule := range rules {
		if rule.EnableStatusCheck {
			out = append(out, toRequiredBuild(rule))
		}
	}
	out = out[min(start, len(out)):]
	ctx.JSON(http.StatusOK, newPage(out[:min(limit+1, len(out))], start, limit))
}

// planRequiredBuild checks a request: the rule name and the status check contexts. On false it has answered.
func planRequiredBuild(ctx *context.APIContext) (string, []string, bool) {
	var req requiredBuildRequest
	if !readJSON(ctx, &req) {
		return "", nil, false
	}
	if req.ExemptRefMatcher != nil && req.ExemptRefMatcher.Type.ID != "" {
		ctx.Error(http.StatusBadRequest, "", "exemptRefMatcher is not supported by gitdepo: required status checks apply to every pull request into the branch.")
		return "", nil, false
	}
	if req.RequiredForMergeQueue != nil && !*req.RequiredForMergeQueue || req.RequiredForPullRequest != nil && !*req.RequiredForPullRequest {
		ctx.Error(http.StatusBadRequest, "", "gitdepo requires the builds for pull requests and the merge queue alike.")
		return "", nil, false
	}
	name, ok := ruleName(ctx, "refMatcher", req.RefMatcher)
	if !ok {
		return "", nil, false
	}
	if len(req.BuildParentKeys) == 0 || len(req.BuildParentKeys) > 100 {
		ctx.Error(http.StatusBadRequest, "", "buildParentKeys must hold between 1 and 100 keys.")
		return "", nil, false
	}
	contexts := make([]string, 0, len(req.BuildParentKeys))
	for _, key := range req.BuildParentKeys {
		if key == "" || len(key) > 255 {
			ctx.Error(http.StatusBadRequest, "", "A build key must have between 1 and 255 characters.")
			return "", nil, false
		}
		if c := glob.QuoteMeta(key); !slices.Contains(contexts, c) {
			contexts = append(contexts, c)
		}
	}
	return name, contexts, true
}

// setRequiredBuilds stores the contexts as the required status checks of the rule of name, making the rule if there
// is none; a rule that has some already answers 409.
func setRequiredBuilds(ctx *context.APIContext, l ruleLevel, name string, contexts []string) (*git_model.ProtectedBranch, bool) {
	rule, err := l.ruleByName(ctx, name)
	if err != nil {
		serverError(ctx, "ruleByName", err)
		return nil, false
	}
	if rule == nil {
		rule = newRule(name)
	} else if rule.EnableStatusCheck {
		ctx.Error(http.StatusConflict, "", fmt.Sprintf("The branch has required builds already (condition %d): update them.", rule.ID))
		return nil, false
	}
	rule.EnableStatusCheck, rule.StatusCheckContexts = true, contexts
	return rule, l.save(ctx, rule, listsOf(rule))
}

// CreateRequiredBuild creates a required builds condition: required status checks of the branch's rule.
func CreateRequiredBuild(ctx *context.APIContext) {
	name, contexts, ok := planRequiredBuild(ctx)
	if !ok {
		return
	}
	if rule, ok := setRequiredBuilds(ctx, levelOf(ctx), name, contexts); ok {
		ctx.JSON(http.StatusOK, toRequiredBuild(rule))
	}
}

// findRequiredBuild loads the condition of `{id}`; a missing one answers 404.
func findRequiredBuild(ctx *context.APIContext, l ruleLevel) (*git_model.ProtectedBranch, bool) {
	setNotFound(ctx.Req.Context(), exNoSuchEntity, fmt.Sprintf("Required builds condition %s does not exist.", ctx.Params("id")))
	rule, err := l.ruleByID(ctx, ctx.ParamsInt64("id"))
	if err != nil {
		serverError(ctx, "ruleByID", err)
		return nil, false
	}
	if rule == nil || !rule.EnableStatusCheck {
		ctx.NotFound()
		return nil, false
	}
	return rule, true
}

// UpdateRequiredBuild changes a required builds condition. A new branch moves the checks to that branch's rule,
// whose ID the condition then has.
func UpdateRequiredBuild(ctx *context.APIContext) {
	l := levelOf(ctx)
	rule, ok := findRequiredBuild(ctx, l)
	if !ok {
		return
	}
	name, contexts, ok := planRequiredBuild(ctx)
	if !ok {
		return
	}
	if name != rule.RuleName {
		// the new one first: in between, both require the builds
		moved, ok := setRequiredBuilds(ctx, l, name, contexts)
		if !ok {
			return
		}
		rule.EnableStatusCheck, rule.StatusCheckContexts = false, nil
		if l.save(ctx, rule, listsOf(rule)) {
			ctx.JSON(http.StatusOK, toRequiredBuild(moved))
		}
		return
	}
	rule.StatusCheckContexts = contexts
	if l.save(ctx, rule, listsOf(rule)) {
		ctx.JSON(http.StatusOK, toRequiredBuild(rule))
	}
}

// DeleteRequiredBuild deletes a required builds condition: the rule's required status checks; the rule stays.
func DeleteRequiredBuild(ctx *context.APIContext) {
	l := levelOf(ctx)
	rule, ok := findRequiredBuild(ctx, l)
	if !ok {
		return
	}
	rule.EnableStatusCheck, rule.StatusCheckContexts = false, nil
	if l.save(ctx, rule, listsOf(rule)) {
		ctx.Status(http.StatusNoContent)
	}
}
