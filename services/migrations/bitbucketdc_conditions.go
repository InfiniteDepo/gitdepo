// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	linearglob "forgejo.org/modules/glob"
	"forgejo.org/modules/util"
	pull_service "forgejo.org/services/pull"
	repo_service "forgejo.org/services/repository"
	commitstatus_service "forgejo.org/services/repository/commitstatus"

	"github.com/gobwas/glob"
)

// Default reviewers, required builds and merge checks of Bitbucket become parts of the branch rules of their level:
// approval rules that request reviews, required status checks and the rule's merge blocks. gitdepo applies only the
// first matching rule of a level to a branch, so a condition goes onto a rule only if no other rule of the level could
// match the same branch; otherwise it is reported as unmapped, never put on a rule that would switch another one off.

type bitbucketReviewerCondition struct {
	ID    int64 `json:"id"`
	Scope struct {
		Type string `json:"type"`
	} `json:"scope"`
	SourceRefMatcher bitbucketRefMatcher `json:"sourceRefMatcher"`
	TargetRefMatcher bitbucketRefMatcher `json:"targetRefMatcher"`
	Reviewers        []bitbucketAccount  `json:"reviewers"`
	ReviewerGroups   []struct {
		Name string `json:"name"`
	} `json:"reviewerGroups"`
	RequiredApprovals int64 `json:"requiredApprovals"`
}

type bitbucketRequiredBuild struct {
	ID               int64                `json:"id"`
	BuildParentKeys  []string             `json:"buildParentKeys"`
	RefMatcher       bitbucketRefMatcher  `json:"refMatcher"`
	ExemptRefMatcher *bitbucketRefMatcher `json:"exemptRefMatcher"`
}

// bitbucketPRSettings are the pull request settings of a repository: merge checks and merge strategies.
type bitbucketPRSettings struct {
	MergeConfig              bitbucketMergeConfig `json:"mergeConfig"`
	RequiredApprovers        int64                `json:"requiredApprovers"`
	RequiredAllApprovers     bool                 `json:"requiredAllApprovers"`
	NeedsWork                bool                 `json:"needsWork"`
	RequiredAllTasksComplete bool                 `json:"requiredAllTasksComplete"`
	RequiredSuccessfulBuilds int                  `json:"requiredSuccessfulBuilds"`
}

// bitbucketRuleSet is the branch rules a level gets: the rule items of the plan, and the rules gitdepo has already.
type bitbucketRuleSet struct {
	owner    *BitbucketImportItem
	items    []*BitbucketImportItem
	existing git_model.ProtectedBranchRules
	notes    map[*BitbucketImportItem][]string
}

// ruleFor is the rule item of the level named name: the plan's, or a new one that only carries conditions. Those go
// onto the existing rule of the name (or the default branch protection a new repository gets), whose other settings stay;
// without one, the new rule blocks deletion and force push as every gitdepo rule does. It returns nil and the reason when
// another rule of the level could match a branch the rule matches: gitdepo would apply only one of them to that branch.
func (s *bitbucketRuleSet) ruleFor(name, matcher string) (*BitbucketImportItem, string) {
	var rule *BitbucketImportItem
	for _, it := range s.items {
		if it.Name == name {
			rule = it
		}
	}
	for _, it := range s.items {
		if it != rule && BranchRulesOverlap(it.Name, name) {
			return nil, fmt.Sprintf("the branch rule %s could match the same branches, and gitdepo applies only the first matching rule of a level", it.Name)
		}
	}
	var existing *git_model.ProtectedBranch
	for _, r := range s.existing {
		if r.RuleName == name {
			existing = r
		} else if !slices.ContainsFunc(s.items, func(it *BitbucketImportItem) bool { return it.Name == r.RuleName }) && BranchRulesOverlap(r.RuleName, name) {
			return nil, fmt.Sprintf("the existing branch rule %s could match the same branches, and gitdepo applies only the first matching rule of a level", util.StripControl(r.RuleName))
		}
	}
	if rule == nil {
		rule = &BitbucketImportItem{Kind: "rule", Bitbucket: util.StripControl(s.owner.Bitbucket + " " + matcher), Name: name, Target: s.owner.Name}
		rule.parent, rule.carrier = s.owner, true
		if existing != nil {
			r := *existing
			rule.rule = &r
		} else {
			rule.rule = &git_model.ProtectedBranch{RuleName: name, ApplyToAdmins: true, CanPush: true}
			s.notes[rule] = []string{"deletion and force push blocked; Bitbucket allowed them"}
		}
		s.items = append(s.items, rule)
	}
	return rule, ""
}

// condition is a report item of a default reviewer condition, required build or merge check: mapped onto rules, or
// with the reason it is unmapped.
func (p *bitbucketPlanner) condition(owner *BitbucketImportItem, kind, what string) *BitbucketImportItem {
	return &BitbucketImportItem{Kind: kind, Bitbucket: util.StripControl(owner.Bitbucket + " " + what), Target: owner.Name, bitbucketPermission: bitbucketPermission{parent: owner}}
}

// BitbucketReviewersRuleName is the name for a default reviewer condition's approval rule that no other approval rule of
// the list has: "Default reviewers", then "Default reviewers 2", ...
func BitbucketReviewersRuleName(rules []*git_model.ApprovalRule) string {
	for n := 1; ; n++ {
		name := BitbucketDefaultReviewersName
		if n > 1 {
			name += fmt.Sprintf(" %d", n)
		}
		if !slices.ContainsFunc(rules, func(r *git_model.ApprovalRule) bool { return strings.EqualFold(r.Name, name) }) {
			return name
		}
	}
}

// BitbucketDefaultReviewersName names the approval rules that stand for Bitbucket's default reviewer conditions.
const BitbucketDefaultReviewersName = "Default reviewers"

// planConditions maps the default reviewer conditions, required builds and (of a repository) merge checks of the level
// onto its rules. It returns the report items of the conditions, which take the outcome of their rules.
func (p *bitbucketPlanner) planConditions(s *bitbucketRuleSet, path string, settings *bitbucketPRSettings) ([]*BitbucketImportItem, error) {
	owner := s.owner
	isRepo := owner.Kind == "repository"
	var out []*BitbucketImportItem
	unmapped := func(item *BitbucketImportItem, reason string) {
		item.set(BitbucketSkipped, "unmapped: "+reason)
		out = append(out, item)
	}

	var conditions []bitbucketReviewerCondition
	if err := p.d.callAPI("default-reviewers/1.0/"+path+"/conditions", nil, &conditions); err != nil && !errors.Is(err, errBitbucketNotFound) {
		return nil, err
	}
	for _, c := range conditions {
		if isRepo && c.Scope.Type != "REPOSITORY" {
			continue // a project's condition, mapped with the project
		}
		var names []string
		for _, u := range c.Reviewers {
			names = append(names, u.Name)
		}
		for _, g := range c.ReviewerGroups {
			names = append(names, "group "+g.Name)
		}
		item := p.condition(owner, "default_reviewers", fmt.Sprintf("default reviewers %d: from %s to %s: %s, %d approval(s)",
			c.ID, c.SourceRefMatcher, c.TargetRefMatcher, strings.Join(names, ", "), c.RequiredApprovals))
		target, _, ok := bitbucketBranchRule(c.TargetRefMatcher.Type.ID, c.TargetRefMatcher.ID)
		if !ok || !validBitbucketRuleName(target, c.TargetRefMatcher.ID) {
			unmapped(item, "the target matcher has no branch rule")
			continue
		}
		source := ""
		if c.SourceRefMatcher.Type.ID != "ANY_REF" {
			if source, _, ok = bitbucketBranchRule(c.SourceRefMatcher.Type.ID, c.SourceRefMatcher.ID); !ok || git_model.ValidateGlobPattern(source, '/') != nil {
				unmapped(item, "the source matcher has no branch pattern")
				continue
			}
		}
		var users []int64
		var dropped, notes []string
		for _, bu := range c.Reviewers {
			u, err := matchBitbucketUser(p.ctx, bu)
			if unmatched, ok := errors.AsType[bitbucketUnmatched](err); ok {
				dropped = append(dropped, util.StripControl(bu.Name)+" ("+string(unmatched)+")")
				continue
			} else if err != nil {
				return nil, err
			}
			if why, err := p.cannotHold(owner, u); err != nil {
				return nil, err
			} else if why != "" {
				dropped = append(dropped, u.Name+" ("+why+")")
			} else if !slices.Contains(users, u.ID) {
				users = append(users, u.ID)
			}
		}
		for _, g := range c.ReviewerGroups {
			dropped = append(dropped, "group "+util.StripControl(g.Name))
		}
		if len(dropped) > 0 {
			notes = append(notes, "reviewers dropped: "+strings.Join(dropped, ", "))
		}
		switch {
		case len(users) == 0:
			unmapped(item, strings.Join(append(notes, "no reviewer could be mapped"), "; "))
			continue
		case int64(len(users)) < c.RequiredApprovals:
			unmapped(item, strings.Join(append(notes, fmt.Sprintf("%d approval(s) needed from %d mapped reviewer(s)", c.RequiredApprovals, len(users))), "; "))
			continue
		}
		rule, why := s.ruleFor(target, c.TargetRefMatcher.ID)
		if rule == nil {
			unmapped(item, why)
			continue
		}
		if len(rule.approvals) >= git_model.MaxApprovalRules {
			unmapped(item, fmt.Sprintf("the branch rule %s can't have more than %d approval rules", rule.Name, git_model.MaxApprovalRules))
			continue
		}
		if source != "" && c.RequiredApprovals > 0 {
			notes = append(notes, "the approvals are required of pull requests from any branch")
		}
		item.approval = &git_model.ApprovalRule{
			Name: BitbucketReviewersRuleName(rule.approvals), RequiredCount: c.RequiredApprovals, UserIDs: users, RequestReviews: true, SourceBranchPattern: source,
		}
		rule.approvals = append(rule.approvals, item.approval)
		item.Name, item.rules, item.partial = rule.Name, []*BitbucketImportItem{rule}, len(dropped) > 0
		item.Reason = util.StripControl(strings.Join(notes, "; "))
		out = append(out, item)
	}

	if !isRepo {
		return out, nil
	}
	builds, err := callAPIPaged[bitbucketRequiredBuild](p.d, "required-builds/latest/"+path+"/conditions")
	if err != nil && !errors.Is(err, errBitbucketNotFound) {
		return nil, err
	}
	for _, b := range builds {
		item := p.condition(owner, "required_builds", fmt.Sprintf("required builds %d: %s on %s", b.ID, strings.Join(b.BuildParentKeys, ", "), b.RefMatcher))
		target, _, ok := bitbucketBranchRule(b.RefMatcher.Type.ID, b.RefMatcher.ID)
		if !ok || !validBitbucketRuleName(target, b.RefMatcher.ID) {
			unmapped(item, "the branch matcher has no branch rule")
			continue
		}
		var contexts []string
		for _, key := range b.BuildParentKeys {
			if key == "" || len(key) > 255 || strings.ContainsFunc(key, unicode.IsControl) {
				unmapped(item, "a build key isn't usable as a status check")
				contexts = nil
				break
			}
			contexts = append(contexts, glob.QuoteMeta(key))
		}
		if item.Status != "" {
			continue
		} else if len(contexts) == 0 {
			unmapped(item, "no build key")
			continue
		}
		rule, why := s.ruleFor(target, b.RefMatcher.ID)
		if rule == nil {
			unmapped(item, why)
			continue
		}
		rule.rule.EnableStatusCheck = true
		for _, c := range contexts {
			if !slices.Contains(rule.rule.StatusCheckContexts, c) {
				rule.rule.StatusCheckContexts = append(rule.rule.StatusCheckContexts, c)
			}
		}
		item.Name, item.rules = rule.Name, []*BitbucketImportItem{rule}
		if b.ExemptRefMatcher != nil && b.ExemptRefMatcher.Type.ID != "" {
			item.Reason = "exempt branches not imported: the builds are required of every pull request"
		}
		out = append(out, item)
	}

	if item := p.planMergeChecks(s, settings); item != nil {
		out = append(out, item)
	}
	return out, nil
}

// validBitbucketRuleName reports whether a translated matcher is a usable rule name.
func validBitbucketRuleName(name, matcherID string) bool {
	_, err := linearglob.CompileExact(name, '/')
	return err == nil && len(name) <= 255 && !strings.ContainsFunc(matcherID, unicode.IsControl)
}

// planMergeChecks maps the merge checks of a repository onto every rule of the repository and its default branch:
// Bitbucket checks every pull request of the repository, gitdepo the pull requests into a branch with a rule.
func (p *bitbucketPlanner) planMergeChecks(s *bitbucketRuleSet, settings *bitbucketPRSettings) *BitbucketImportItem {
	var checks, mapped, notes []string
	if settings.RequiredApprovers > 0 {
		checks = append(checks, fmt.Sprintf("%d approval(s)", settings.RequiredApprovers))
	}
	if settings.RequiredAllApprovers {
		checks = append(checks, "all reviewers approve")
		notes = append(notes, `"all reviewers approve" mapped to blocking on review requests, which a comment review also answers`)
	}
	if settings.NeedsWork {
		checks = append(checks, `no "needs work"`)
	}
	if settings.RequiredAllTasksComplete {
		checks = append(checks, "all tasks resolved")
	}
	if settings.RequiredSuccessfulBuilds > 0 {
		checks = append(checks, fmt.Sprintf("%d successful build(s)", settings.RequiredSuccessfulBuilds))
		notes = append(notes, "unmapped: a number of successful builds (gitdepo requires named builds)")
	}
	if len(checks) == 0 {
		return nil
	}
	item := p.condition(s.owner, "merge_checks", "merge checks: "+strings.Join(checks, ", "))
	if len(checks) == 1 && settings.RequiredSuccessfulBuilds > 0 {
		item.set(BitbucketSkipped, "unmapped: a number of successful builds (gitdepo requires named builds)")
		return item
	}
	if s.owner.defaultBranch != "" {
		name := s.owner.defaultBranch
		if git_model.IsRuleNameSpecial(name) {
			name = glob.QuoteMeta(name)
		}
		if _, why := s.ruleFor(name, "refs/heads/"+s.owner.defaultBranch); why != "" {
			notes = append(notes, "no rule for the default branch: "+why)
		}
	}
	for _, rule := range s.items {
		r := rule.rule
		r.RequiredApprovals = max(r.RequiredApprovals, settings.RequiredApprovers)
		r.BlockOnOfficialReviewRequests = r.BlockOnOfficialReviewRequests || settings.RequiredAllApprovers
		r.BlockOnRejectedReviews = r.BlockOnRejectedReviews || settings.NeedsWork
		r.BlockOnIncompleteTasks = r.BlockOnIncompleteTasks || settings.RequiredAllTasksComplete
		item.rules = append(item.rules, rule)
		mapped = append(mapped, rule.Name)
	}
	if len(mapped) == 0 {
		item.set(BitbucketSkipped, strings.Join(append(notes, "unmapped: no branch rule to put them on"), "; "))
		return item
	}
	item.Name = util.StripControl("branch rules " + strings.Join(mapped, ", "))
	item.partial = settings.RequiredSuccessfulBuilds > 0 || settings.RequiredAllApprovers
	item.Reason = util.StripControl(strings.Join(append(notes, "pull requests into other branches have no merge checks"), "; "))
	return item
}

// sameApprovalRule reports whether a stored approval rule asks for exactly what an imported one asks, whatever its name.
func sameApprovalRule(want, have *git_model.ApprovalRule) bool {
	return want.RequiredCount == have.RequiredCount && util.SliceSortedEqual(want.UserIDs, have.UserIDs) && len(have.TeamIDs) == 0 &&
		have.PathPatterns == "" && !have.RequireCodeOwners && want.RequestReviews == have.RequestReviews && want.SourceBranchPattern == have.SourceBranchPattern
}

// finishConditions gives the condition items the status of their rules: created (or partial) when every rule was
// written or reused, else the rules' outcome.
func finishConditions(items []*BitbucketImportItem) {
items:
	for _, item := range items {
		if len(item.rules) == 0 {
			continue
		}
		status, reason := BitbucketReused, item.Reason
		for _, rule := range item.rules {
			if rule.approvalsKept && item.approval != nil {
				item.set(BitbucketSkipped, "unmapped: the approval rules of the existing rule "+rule.Name+" can't take more")
				continue items
			} else if item.approval != nil && slices.Contains(rule.droppedApprovals, item.approval) {
				item.set(BitbucketSkipped, "unmapped: a reviewer can't hold the branch rule "+rule.Name)
				continue items
			}
			switch rule.Status {
			case BitbucketPlanned, BitbucketCreated:
				if status == BitbucketReused {
					status = rule.Status
				}
			case BitbucketReused:
			case BitbucketPartial: // the rule kept stricter settings of its own
				if rule.wrote && status == BitbucketReused {
					status = BitbucketCreated
				}
			default:
				status, reason = cmp.Or(rule.Status, BitbucketSkipped), strings.TrimPrefix(reason+"; its branch rule "+rule.Name+" is "+rule.Status, "; ")
			}
		}
		if item.partial && (status == BitbucketCreated || status == BitbucketReused) {
			status = BitbucketPartial
		}
		item.set(status, reason)
	}
}

// planMergeStrategies maps the merge strategies of a repository (its own, or its project's) onto its merge styles.
// gitdepo sets them per repository, so a project's configuration is reported with each repository that uses it.
func (p *bitbucketPlanner) planMergeStrategies(owner *BitbucketImportItem, c bitbucketMergeConfig) error {
	if c.Type != "REPOSITORY" && c.Type != "PROJECT" {
		return nil
	}
	item := p.condition(owner, "merge_strategies", c.String())
	if c.Type == "PROJECT" {
		item.Bitbucket += " (from the project)"
	}
	var unsupported []string
	for _, s := range c.Strategies {
		if !s.Enabled {
			continue
		}
		style, err := pull_service.MergeStyleOfBitbucketStrategy(s.ID)
		if err != nil {
			unsupported = append(unsupported, util.StripControl(err.Error()))
		} else if !slices.Contains(item.mergeStyles, style) {
			item.mergeStyles = append(item.mergeStyles, style)
		}
	}
	notes := unsupported
	if len(item.mergeStyles) == 0 {
		p.add(item, BitbucketSkipped, "unmapped: "+strings.Join(append(notes, "no strategy gitdepo supports"), "; "))
		return nil
	}
	item.defaultStyle = item.mergeStyles[0]
	if style, err := pull_service.MergeStyleOfBitbucketStrategy(c.DefaultStrategy.ID); err == nil && slices.Contains(item.mergeStyles, style) {
		item.defaultStyle = style
	} else {
		notes = append(notes, "default "+string(item.defaultStyle))
	}
	var names []string
	for _, s := range item.mergeStyles {
		names = append(names, string(s))
	}
	item.Name, item.partial = "merge styles "+strings.Join(names, ", ")+", default "+string(item.defaultStyle), len(notes) > 0
	if len(unsupported) > 0 {
		notes[0] = "unmapped: " + notes[0]
	}
	status := BitbucketPlanned
	if owner.repo != nil {
		u, err := owner.repo.GetUnit(p.ctx, unit.TypePullRequests)
		if err != nil {
			p.add(item, BitbucketSkipped, "pull requests are off in the repository")
			return nil
		}
		cfg := u.PullRequestsConfig()
		if sameMergeStyles(cfg, item.mergeStyles, item.defaultStyle) {
			status = BitbucketReused
		} else {
			p.add(item, BitbucketSkipped, "the repository's merge styles differ from Bitbucket's, kept as is")
			return nil
		}
	}
	p.add(item, status, strings.Join(notes, "; "))
	return nil
}

// bitbucketMergeStyleFlags are the merge styles a Bitbucket strategy maps to, with the setting that allows each.
var bitbucketMergeStyleFlags = []struct {
	style repo_model.MergeStyle
	flag  func(*repo_model.PullRequestsConfig) *bool
}{
	{repo_model.MergeStyleMerge, func(c *repo_model.PullRequestsConfig) *bool { return &c.AllowMerge }},
	{repo_model.MergeStyleRebase, func(c *repo_model.PullRequestsConfig) *bool { return &c.AllowRebase }},
	{repo_model.MergeStyleRebaseMerge, func(c *repo_model.PullRequestsConfig) *bool { return &c.AllowRebaseMerge }},
	{repo_model.MergeStyleSquash, func(c *repo_model.PullRequestsConfig) *bool { return &c.AllowSquash }},
	{repo_model.MergeStyleFastForwardOnly, func(c *repo_model.PullRequestsConfig) *bool { return &c.AllowFastForwardOnly }},
}

func sameMergeStyles(cfg *repo_model.PullRequestsConfig, styles []repo_model.MergeStyle, def repo_model.MergeStyle) bool {
	for _, f := range bitbucketMergeStyleFlags {
		if *f.flag(cfg) != slices.Contains(styles, f.style) {
			return false
		}
	}
	return cfg.DefaultMergeStyle == def
}

// applyBitbucketMergeStyles allows exactly the planned merge styles in the repository, with its default, through the
// path of the repository settings; the manual merge setting stays.
func applyBitbucketMergeStyles(ctx context.Context, repo *repo_model.Repository, item *BitbucketImportItem) error {
	u, err := repo.GetUnit(ctx, unit.TypePullRequests)
	if err != nil {
		return errBitbucketNoPullRequests
	}
	cfg := *u.PullRequestsConfig()
	for _, f := range bitbucketMergeStyleFlags {
		*f.flag(&cfg) = slices.Contains(item.mergeStyles, f.style)
	}
	cfg.DefaultMergeStyle = item.defaultStyle
	return repo_service.UpdateRepositoryUnits(ctx, repo, []repo_model.RepoUnit{{RepoID: repo.ID, Type: unit.TypePullRequests, Config: &cfg}}, nil)
}

var errBitbucketNoPullRequests = errors.New("pull requests are off in the repository")

// maxBitbucketBuildCommits caps the commits whose build statuses one repository imports.
const maxBitbucketBuildCommits = 500

type bitbucketBuildStatus struct {
	Key         string `json:"key"`
	State       string `json:"state"`
	URL         string `json:"url"`
	Description string `json:"description"`
}

// importBitbucketBuildStatuses copies the build statuses of the branch heads and the heads of open pull requests of a
// repository as commit statuses, and reports them (nil if there were none). Bitbucket lists the statuses of a commit only by commit
// (build-status/1.0), so a fork's statuses of the same commit come along. A status of a commit the repository doesn't have, of an unknown
// state or with a key that can't be a status context is left out and counted.
func importBitbucketBuildStatuses(ctx context.Context, d *BitbucketDataCenterDownloader, doer *user_model.User, repo *repo_model.Repository, ritem *BitbucketImportItem) *BitbucketImportItem {
	item := &BitbucketImportItem{Kind: "build_statuses", Bitbucket: ritem.Bitbucket + " build statuses", Name: ritem.Name}
	path := "api/1.0/projects/" + ritem.key + "/repos/" + ritem.slug
	var commits []string
	add := func(sha string) {
		if sha != "" && !slices.Contains(commits, sha) {
			commits = append(commits, sha)
		}
	}
	branches, err := callAPIPaged[bitbucketRef](d, path+"/branches")
	if err == nil {
		for _, b := range branches {
			add(b.LatestCommit)
		}
		var prs []struct {
			FromRef bitbucketRef `json:"fromRef"`
		}
		prs, err = callAPIPaged[struct {
			FromRef bitbucketRef `json:"fromRef"`
		}](d, path+"/pull-requests") // the open ones
		for _, pr := range prs {
			add(pr.FromRef.LatestCommit)
		}
	}
	if err != nil {
		item.set(BitbucketFailed, err.Error())
		return item
	}
	var notes []string
	if len(commits) > maxBitbucketBuildCommits {
		notes = append(notes, fmt.Sprintf("only the statuses of %d of %d commits", maxBitbucketBuildCommits, len(commits)))
		commits = commits[:maxBitbucketBuildCommits]
	}
	created, left := 0, 0
	for _, sha := range commits {
		if ctx.Err() != nil {
			item.set(BitbucketFailed, "the import was cancelled")
			return item
		}
		statuses, err := callAPIPaged[bitbucketBuildStatus](d, "build-status/1.0/commits/"+url.PathEscape(sha))
		if err != nil {
			item.set(BitbucketFailed, err.Error())
			return item
		}
		// a resumed import copied some of them already: Bitbucket keeps one status per key and commit
		existing, _, err := git_model.GetLatestCommitStatus(ctx, repo.ID, sha, db.ListOptionsAll)
		if err != nil {
			item.set(BitbucketFailed, err.Error())
			return item
		}
		for _, s := range statuses {
			status := bitbucketCommitStatus(s)
			if status == nil {
				left++
				continue
			}
			if slices.ContainsFunc(existing, func(e *git_model.CommitStatus) bool { return e.Context == status.Context }) {
				created++
				continue
			}
			if err := commitstatus_service.CreateCommitStatus(ctx, repo, doer, sha, status); err != nil {
				if _, missing := errors.AsType[git.ErrNotExist](err); missing {
					left++
					continue
				}
				item.set(BitbucketFailed, fmt.Sprintf("%d commit status(es) created, then: %v", created, err))
				return item
			}
			created++
		}
	}
	if created+left == 0 {
		return nil
	}
	item.Name = fmt.Sprintf("%s: %d commit status(es)", ritem.Name, created)
	status := BitbucketCreated
	if left > 0 {
		status = BitbucketPartial
		notes = append(notes, fmt.Sprintf("%d left out (unknown state, unusable key or a commit not imported)", left))
	}
	item.set(status, strings.Join(notes, "; "))
	return item
}

// bitbucketCommitStatus is the commit status of a build status, nil if it has none; a URL that isn't plain http(s) is
// dropped, and user info is removed from the others.
func bitbucketCommitStatus(s bitbucketBuildStatus) *git_model.CommitStatus {
	state, ok := BitbucketBuildStates[s.State]
	if !ok || s.Key == "" || len(s.Key) > 255 || strings.ContainsFunc(s.Key, unicode.IsControl) {
		return nil
	}
	status := &git_model.CommitStatus{State: state, Context: s.Key, Description: util.TruncateRunes(util.StripControl(s.Description), 1000)}
	if u, err := url.Parse(s.URL); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && len(s.URL) <= 1024 {
		u.User = nil
		status.TargetURL = u.String()
	}
	return status
}
