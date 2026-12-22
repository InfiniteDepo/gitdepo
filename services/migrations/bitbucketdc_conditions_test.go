// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"fmt"
	"testing"

	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	api "forgejo.org/modules/structs"
	pull_service "forgejo.org/services/pull"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBitbucketRuleSetRuleFor(t *testing.T) {
	owner := &BitbucketImportItem{Kind: "repository", Bitbucket: "PRJ/api", Name: "org/prj/api"}
	release := &BitbucketImportItem{Kind: "rule", Name: "release/*"}
	release.rule = &git_model.ProtectedBranch{RuleName: "release/*"}
	s := &bitbucketRuleSet{
		owner: owner, items: []*BitbucketImportItem{release}, notes: map[*BitbucketImportItem][]string{},
		existing: git_model.ProtectedBranchRules{{RuleName: "Hotfix"}, {RuleName: "release/*"}},
	}

	rule, why := s.ruleFor("release/*", "refs/heads/release/*")
	assert.Same(t, release, rule, "the plan's rule of that name")
	assert.Empty(t, why)

	rule, why = s.ruleFor("release/1.0", "refs/heads/release/1.0")
	assert.Nil(t, rule, "a plain rule would switch the release/* rule off for release/1.0")
	assert.Contains(t, why, "release/*")

	rule, why = s.ruleFor("hotfix", "refs/heads/hotfix")
	assert.Nil(t, rule, "plain names match case-insensitively: an existing rule Hotfix")
	assert.Contains(t, why, "existing branch rule Hotfix")

	rule, why = s.ruleFor("master", "refs/heads/master")
	require.NotNil(t, rule, why)
	assert.Equal(t, "master", rule.Name)
	assert.Equal(t, "PRJ/api refs/heads/master", rule.Bitbucket)
	assert.Same(t, owner, rule.parent)
	assert.Equal(t, &git_model.ProtectedBranch{RuleName: "master", ApplyToAdmins: true, CanPush: true}, rule.rule)
	assert.Equal(t, []string{"deletion and force push blocked; Bitbucket allowed them"}, s.notes[rule])
	assert.Len(t, s.items, 2)

	assert.True(t, rule.carrier)
	assert.Len(t, s.items, 2)

	again, _ := s.ruleFor("master", "refs/heads/master")
	assert.Same(t, rule, again, "made once")

	s.existing = append(s.existing, &git_model.ProtectedBranch{ID: 9, RuleName: "main", DefaultBranchProtection: true})
	rule, why = s.ruleFor("main", "refs/heads/main")
	require.NotNil(t, rule, why)
	assert.True(t, rule.carrier)
	assert.Equal(t, &git_model.ProtectedBranch{ID: 9, RuleName: "main", DefaultBranchProtection: true}, rule.rule, "starts from the existing rule")
	assert.Empty(t, s.notes[rule])
}

func TestBitbucketReviewersRuleName(t *testing.T) {
	assert.Equal(t, "Default reviewers", BitbucketReviewersRuleName(nil))
	assert.Equal(t, "Default reviewers 2", BitbucketReviewersRuleName([]*git_model.ApprovalRule{{Name: "default REVIEWERS"}}))
	assert.Equal(t, "Default reviewers 3", BitbucketReviewersRuleName([]*git_model.ApprovalRule{{Name: "Default reviewers"}, {Name: "Default reviewers 2"}}))
}

func TestBitbucketCommitStatus(t *testing.T) {
	s := bitbucketCommitStatus(bitbucketBuildStatus{Key: "ci", State: "SUCCESSFUL", URL: "https://ci.example.com/1", Description: "ok\x1b[2J"})
	require.NotNil(t, s)
	assert.Equal(t, git_model.CommitStatus{State: api.CommitStatusSuccess, Context: "ci", TargetURL: "https://ci.example.com/1", Description: "ok?[2J"}, *s)

	for state, want := range map[string]api.CommitStatusState{
		"FAILED": api.CommitStatusFailure, "INPROGRESS": api.CommitStatusPending, "CANCELLED": api.CommitStatusError, "UNKNOWN": api.CommitStatusWarning,
	} {
		s := bitbucketCommitStatus(bitbucketBuildStatus{Key: "ci", State: state})
		require.NotNil(t, s, state)
		assert.Equal(t, want, s.State)
	}
	s = bitbucketCommitStatus(bitbucketBuildStatus{Key: "ci", State: "FAILED", URL: "https://" + "bot:" + "hunter" + "@ci.example.com/2?x=1"})
	require.NotNil(t, s)
	assert.Equal(t, "https://ci.example.com/2?x=1", s.TargetURL, "no user info")

	for _, u := range []string{"javascript:alert(1)", "ftp://ci.example.com/x", "https://", "not a url"} {
		s := bitbucketCommitStatus(bitbucketBuildStatus{Key: "ci", State: "FAILED", URL: u})
		require.NotNil(t, s, u)
		assert.Empty(t, s.TargetURL, "only plain http(s) links: %s", u)
	}
	for _, bad := range []bitbucketBuildStatus{
		{Key: "ci", State: "NOT_A_STATE"},
		{Key: "", State: "FAILED"},
		{Key: "c\ni", State: "FAILED"},
		{Key: string(make([]byte, 256)), State: "FAILED"},
	} {
		assert.Nil(t, bitbucketCommitStatus(bad), "%q %s", bad.Key, bad.State)
	}
}

func TestFinishConditions(t *testing.T) {
	rule := func(status string) *BitbucketImportItem {
		return &BitbucketImportItem{Name: "r-" + status, Status: status}
	}
	for _, c := range []struct {
		rules   []*BitbucketImportItem
		partial bool
		want    string
	}{
		{[]*BitbucketImportItem{rule(BitbucketPlanned)}, false, BitbucketPlanned},
		{[]*BitbucketImportItem{rule(BitbucketReused), rule(BitbucketCreated)}, false, BitbucketCreated},
		{[]*BitbucketImportItem{rule(BitbucketReused)}, false, BitbucketReused},
		{[]*BitbucketImportItem{rule(BitbucketCreated)}, true, BitbucketPartial},
		{[]*BitbucketImportItem{rule(BitbucketPlanned)}, true, BitbucketPlanned},
		{[]*BitbucketImportItem{rule(BitbucketCreated), rule(BitbucketFailed)}, true, BitbucketFailed},
		{[]*BitbucketImportItem{rule(BitbucketSkipped)}, false, BitbucketSkipped},
	} {
		item := &BitbucketImportItem{Reason: "note"}
		item.rules, item.partial = c.rules, c.partial
		finishConditions([]*BitbucketImportItem{item})
		assert.Equal(t, c.want, item.Status)
		if c.want == BitbucketFailed || c.want == BitbucketSkipped {
			assert.Contains(t, item.Reason, "its branch rule r-"+c.want+" is "+c.want)
		} else {
			assert.Equal(t, "note", item.Reason)
		}
	}
	kept := rule(BitbucketReused)
	kept.approvalsKept = true
	item := &BitbucketImportItem{}
	item.rules, item.approval = []*BitbucketImportItem{kept}, &git_model.ApprovalRule{}
	build := &BitbucketImportItem{}
	build.rules = []*BitbucketImportItem{kept}
	finishConditions([]*BitbucketImportItem{item, build})
	assert.Equal(t, BitbucketSkipped, item.Status)
	assert.Equal(t, "unmapped: the approval rules of the existing rule r-reused can't take more", item.Reason)
	assert.Equal(t, BitbucketReused, build.Status, "only default reviewers need room for an approval rule")

	stricter := rule(BitbucketPartial)
	for wrote, want := range map[bool]string{true: BitbucketCreated, false: BitbucketReused} {
		stricter.wrote = wrote
		item := &BitbucketImportItem{}
		item.rules = []*BitbucketImportItem{stricter}
		finishConditions([]*BitbucketImportItem{item})
		assert.Equal(t, want, item.Status, "a rule that kept stricter settings of its own")
	}

	approval := &git_model.ApprovalRule{Name: "Default reviewers"}
	written := rule(BitbucketCreated)
	written.droppedApprovals = []*git_model.ApprovalRule{approval}
	item = &BitbucketImportItem{}
	item.rules, item.approval = []*BitbucketImportItem{written}, approval
	other := &BitbucketImportItem{}
	other.rules, other.approval = []*BitbucketImportItem{written}, &git_model.ApprovalRule{Name: "Default reviewers 2"}
	finishConditions([]*BitbucketImportItem{item, other})
	assert.Equal(t, BitbucketSkipped, item.Status, "its approval rule was dropped when the rule was written")
	assert.Equal(t, "unmapped: a reviewer can't hold the branch rule r-created", item.Reason)
	assert.Equal(t, BitbucketCreated, other.Status)

	unmapped := &BitbucketImportItem{Status: BitbucketSkipped, Reason: "unmapped: x"}
	finishConditions([]*BitbucketImportItem{unmapped})
	assert.Equal(t, BitbucketSkipped, unmapped.Status, "an item without rules keeps its status")
}

func TestSameMergeStyles(t *testing.T) {
	styles := []repo_model.MergeStyle{repo_model.MergeStyleMerge, repo_model.MergeStyleSquash}
	cfg := &repo_model.PullRequestsConfig{AllowMerge: true, AllowSquash: true, AllowManualMerge: true, DefaultMergeStyle: repo_model.MergeStyleSquash}
	assert.True(t, sameMergeStyles(cfg, styles, repo_model.MergeStyleSquash), "the manual merge setting doesn't count")
	assert.False(t, sameMergeStyles(cfg, styles, repo_model.MergeStyleMerge))
	cfg.AllowRebase = true
	assert.False(t, sameMergeStyles(cfg, styles, repo_model.MergeStyleSquash))
}

func TestMergeBitbucketApprovals(t *testing.T) {
	stored := []*git_model.ApprovalRule{{ID: 7, Name: "Default reviewers", RequiredCount: 2, UserIDs: []int64{4}}}
	same := &git_model.ApprovalRule{Name: "Reviewers", RequiredCount: 1, UserIDs: []int64{5, 4}, RequestReviews: true}
	all, ok := mergeBitbucketApprovals(append(stored, &git_model.ApprovalRule{ID: 8, Name: "Mine", RequiredCount: 1, UserIDs: []int64{4, 5}, RequestReviews: true}), []*git_model.ApprovalRule{same})
	assert.True(t, ok)
	assert.Len(t, all, 2, "a rule asking the same is not added again, whatever its name")

	all, ok = mergeBitbucketApprovals(stored, []*git_model.ApprovalRule{{Name: "Default reviewers", RequiredCount: 1, UserIDs: []int64{5}, RequestReviews: true}})
	assert.True(t, ok)
	require.Len(t, all, 2)
	assert.Equal(t, int64(7), all[0].ID, "the stored rules stay")
	assert.Equal(t, "Default reviewers 2", all[1].Name)

	many := make([]*git_model.ApprovalRule, git_model.MaxApprovalRules)
	for i := range many {
		many[i] = &git_model.ApprovalRule{Name: fmt.Sprint(i), RequiredCount: 1, UserIDs: []int64{int64(i + 1)}}
	}
	_, ok = mergeBitbucketApprovals(many, []*git_model.ApprovalRule{same})
	assert.False(t, ok)
}

func TestWithBitbucketConditions(t *testing.T) {
	have := &git_model.ProtectedBranch{RuleName: "main", DefaultBranchProtection: true, RequiredApprovals: 3, EnableStatusCheck: true, StatusCheckContexts: []string{"ci"}, BlockOnRejectedReviews: true}
	want := &git_model.ProtectedBranch{RuleName: "main", ApplyToAdmins: true, CanPush: true, RequiredApprovals: 1, EnableStatusCheck: true, StatusCheckContexts: []string{"lint", "ci"}, BlockOnIncompleteTasks: true}
	got := withBitbucketConditions(have, want)
	assert.False(t, got.CanPush)
	assert.False(t, got.ApplyToAdmins)
	assert.True(t, got.DefaultBranchProtection)
	assert.EqualValues(t, 3, got.RequiredApprovals, "never lowered")
	assert.Equal(t, []string{"ci", "lint"}, got.StatusCheckContexts)
	assert.True(t, got.BlockOnRejectedReviews)
	assert.True(t, got.BlockOnIncompleteTasks)
	assert.Equal(t, []string{"ci"}, have.StatusCheckContexts, "have is not changed")
	assert.False(t, git_model.ChangesDefaultProtection(have, got))
}

func TestBitbucketOverlap(t *testing.T) {
	planned := &BitbucketImportItem{Name: "hotfix/*"}
	s := &bitbucketRuleSet{items: []*BitbucketImportItem{planned}, existing: git_model.ProtectedBranchRules{
		{ID: 1, RuleName: "release/**"}, {ID: 2, RuleName: "main", DefaultBranchProtection: true}, {ID: 3, RuleName: "hotfix/*"}, {RuleName: "Develop"},
	}}
	assert.Contains(t, bitbucketOverlap(s, "release/1.0"), "the existing branch rule release/** could match the same branches")
	assert.Contains(t, bitbucketOverlap(s, "**/1.0"), "release/**", "a pattern that would be shadowed by a plain rule, or shadow a pattern")
	assert.Empty(t, bitbucketOverlap(s, "release/**"), "its own name")
	assert.Empty(t, bitbucketOverlap(s, "m*"), "the default branch protection is left aside")
	assert.Empty(t, bitbucketOverlap(s, "hotfix/1"), "a rule the import plans too is combined with it")
	assert.Empty(t, bitbucketOverlap(s, "develop"), "a rule not stored yet (a new repository's protection)")
}

func TestWithBitbucketConditionsEveryStatus(t *testing.T) {
	// a rule that requires every status: naming Bitbucket's build must not let other failing statuses through
	got := withBitbucketConditions(&git_model.ProtectedBranch{EnableStatusCheck: true}, &git_model.ProtectedBranch{EnableStatusCheck: true, StatusCheckContexts: []string{"ci"}})
	assert.Equal(t, []string{"*", "ci"}, got.StatusCheckContexts)
	statuses := []*git_model.CommitStatus{{Context: "ci", State: api.CommitStatusSuccess}, {Context: "lint", State: api.CommitStatusFailure}}
	assert.Equal(t, api.CommitStatusFailure, pull_service.MergeRequiredContextsCommitStatus(statuses, got.StatusCheckContexts), "a failing lint status still blocks")
	assert.Equal(t, api.CommitStatusSuccess, pull_service.MergeRequiredContextsCommitStatus(statuses[:1], got.StatusCheckContexts))

	got = withBitbucketConditions(&git_model.ProtectedBranch{}, &git_model.ProtectedBranch{EnableStatusCheck: true, StatusCheckContexts: []string{"ci"}})
	assert.Equal(t, []string{"ci"}, got.StatusCheckContexts, "no status was required before")
}

func TestBitbucketOnlyNarrows(t *testing.T) {
	open := &git_model.ProtectedBranch{RuleName: "main", DefaultBranchProtection: true, CanPush: true, DeleteAllowlistUserIDs: []int64{2, 3}}
	// listed: pushes go only to its allowlist; each false case below differs from its have in exactly one field
	listed := &git_model.ProtectedBranch{
		RuleName: "main", DefaultBranchProtection: true, CanPush: true, EnableWhitelist: true,
		WhitelistUserIDs: []int64{2}, WhitelistTeamIDs: []int64{1}, WhitelistDeployKeyIDs: []int64{5},
		DeleteAllowlistUserIDs: []int64{2}, DeleteAllowlistTeamIDs: []int64{1}, DeleteAllowlistDeployKeyIDs: []int64{5},
		ForcePushAllowlistUserIDs: []int64{2}, ForcePushAllowlistTeamIDs: []int64{1}, ForcePushAllowlistDeployKeyIDs: []int64{5},
	}
	with := func(have *git_model.ProtectedBranch, change func(*git_model.ProtectedBranch)) *git_model.ProtectedBranch {
		r := *have
		change(&r)
		return &r
	}
	for name, c := range map[string]struct {
		have, r *git_model.ProtectedBranch
		want    bool
	}{
		"unchanged":               {open, open, true},
		"pushes closed":           {open, &git_model.ProtectedBranch{RuleName: "main", DeleteAllowlistUserIDs: []int64{2}}, true},
		"allowlist turned on":     {open, &git_model.ProtectedBranch{RuleName: "main", CanPush: true, EnableWhitelist: true, WhitelistUserIDs: []int64{7}}, true},
		"allowlist loses a user":  {listed, with(listed, func(r *git_model.ProtectedBranch) { r.WhitelistUserIDs = nil }), true},
		"every deploy key off":    {with(listed, func(r *git_model.ProtectedBranch) { r.WhitelistDeployKeys = true }), listed, true},
		"pushes opened":           {&git_model.ProtectedBranch{RuleName: "main"}, &git_model.ProtectedBranch{RuleName: "main", CanPush: true}, false},
		"allowlist turned off":    {&git_model.ProtectedBranch{RuleName: "main", CanPush: true, EnableWhitelist: true}, &git_model.ProtectedBranch{RuleName: "main", CanPush: true}, false},
		"renamed":                 {listed, with(listed, func(r *git_model.ProtectedBranch) { r.RuleName = "other" }), false},
		"unprotected files added": {listed, with(listed, func(r *git_model.ProtectedBranch) { r.UnprotectedFilePatterns = "*" }), false},
		"every deploy key on":     {listed, with(listed, func(r *git_model.ProtectedBranch) { r.WhitelistDeployKeys = true }), false},
		"push to more users":      {listed, with(listed, func(r *git_model.ProtectedBranch) { r.WhitelistUserIDs = []int64{2, 3} }), false},
		"push to a team":          {listed, with(listed, func(r *git_model.ProtectedBranch) { r.WhitelistTeamIDs = []int64{1, 4} }), false},
		"push to a deploy key":    {listed, with(listed, func(r *git_model.ProtectedBranch) { r.WhitelistDeployKeyIDs = []int64{5, 6} }), false},
		"delete to a user":        {listed, with(listed, func(r *git_model.ProtectedBranch) { r.DeleteAllowlistUserIDs = []int64{2, 3} }), false},
		"delete to a team":        {listed, with(listed, func(r *git_model.ProtectedBranch) { r.DeleteAllowlistTeamIDs = []int64{1, 4} }), false},
		"delete to a deploy key":  {listed, with(listed, func(r *git_model.ProtectedBranch) { r.DeleteAllowlistDeployKeyIDs = []int64{5, 6} }), false},
		"force push to a user":    {listed, with(listed, func(r *git_model.ProtectedBranch) { r.ForcePushAllowlistUserIDs = []int64{2, 3} }), false},
		"force push to a team":    {listed, with(listed, func(r *git_model.ProtectedBranch) { r.ForcePushAllowlistTeamIDs = []int64{1, 4} }), false},
		"force push to a key":     {listed, with(listed, func(r *git_model.ProtectedBranch) { r.ForcePushAllowlistDeployKeyIDs = []int64{5, 6} }), false},
	} {
		assert.Equal(t, c.want, bitbucketOnlyNarrows(c.have, c.r), name)
	}
}

func TestShadowedDefaultBranch(t *testing.T) {
	s := &bitbucketRuleSet{existing: git_model.ProtectedBranchRules{{RuleName: "release/1"}, {RuleName: "main", DefaultBranchProtection: true}}}
	glob := &BitbucketImportItem{Name: "{m*,**/m*}"}
	assert.Equal(t, "main", shadowedDefaultBranch(s, glob))
	assert.Empty(t, shadowedDefaultBranch(s, &BitbucketImportItem{Name: "release/*"}))
	assert.Empty(t, shadowedDefaultBranch(s, &BitbucketImportItem{Name: "main"}), "a plain name is the protection's own rule")
	glob.carrier = true
	assert.Empty(t, shadowedDefaultBranch(s, glob), "conditions are checked against the protection when they are planned")
}

func TestRaiseBitbucketRule(t *testing.T) {
	restricted := &BitbucketImportItem{}
	restricted.restrictsDelete, restricted.restrictsForcePush = true, true
	// a default branch protection a user changed, and Bitbucket's read-only with exceptions, deletes and force pushes
	have := &git_model.ProtectedBranch{
		RuleName: "main", DefaultBranchProtection: true, RequireSignedCommits: true, DismissStaleApprovals: true, BlockOnOutdatedBranch: true,
		EnableMergeWhitelist: true, MergeWhitelistUserIDs: []int64{2, 3}, MergeWhitelistTeamIDs: []int64{9},
		EnableApprovalsWhitelist: true, ApprovalsWhitelistUserIDs: []int64{2}, ProtectedFilePatterns: "*.lock", RequiredApprovals: 2,
		DeleteAllowlistUserIDs: []int64{2}, DeleteAllowlistTeamIDs: []int64{9}, ForcePushAllowlistTeamIDs: []int64{9},
	}
	want := &git_model.ProtectedBranch{
		RuleName: "main", ApplyToAdmins: true, CanPush: true, EnableWhitelist: true, WhitelistUserIDs: []int64{3},
		EnableMergeWhitelist: true, MergeWhitelistUserIDs: []int64{3, 4}, DeleteAllowlistUserIDs: []int64{2, 4}, ForcePushAllowlistUserIDs: []int64{4},
		RequiredApprovals: 1,
	}
	got, kept := raiseBitbucketRule(have, want, restricted)
	assert.Equal(t, []string{"push", "merge", "delete", "force push"}, kept)
	assert.False(t, got.CanPush, "never opened")
	assert.False(t, got.EnableWhitelist, "nothing to restrict where nobody pushes")
	assert.True(t, got.EnableMergeWhitelist)
	assert.Equal(t, []int64{3}, got.MergeWhitelistUserIDs, "intersected")
	assert.Equal(t, []int64{9}, got.MergeWhitelistTeamIDs, "Bitbucket has no teams to compare")
	assert.Equal(t, []int64{2}, got.DeleteAllowlistUserIDs)
	assert.Equal(t, []int64{9}, got.DeleteAllowlistTeamIDs)
	assert.Empty(t, got.ForcePushAllowlistUserIDs)
	assert.Equal(t, []int64{9}, got.ForcePushAllowlistTeamIDs)
	assert.True(t, got.ApplyToAdmins)
	assert.EqualValues(t, 2, got.RequiredApprovals)
	assert.True(t, got.RequireSignedCommits)
	assert.True(t, got.DismissStaleApprovals)
	assert.True(t, got.BlockOnOutdatedBranch)
	assert.True(t, got.EnableApprovalsWhitelist)
	assert.Equal(t, []int64{2}, got.ApprovalsWhitelistUserIDs)
	assert.Equal(t, "*.lock", got.ProtectedFilePatterns)
	assert.True(t, got.DefaultBranchProtection)
	assert.False(t, git_model.ChangesDefaultProtection(have, got), "raising the default branch protection needs no permission to relax it")

	// without no-deletes and fast-forward-only, Bitbucket doesn't restrict them: the allowlists stay
	got, kept = raiseBitbucketRule(have, want, &BitbucketImportItem{})
	assert.Equal(t, []string{"push", "merge"}, kept)
	assert.Equal(t, []int64{2}, got.DeleteAllowlistUserIDs)

	// an open rule takes Bitbucket's allowlists
	open := &git_model.ProtectedBranch{RuleName: "main", CanPush: true, DeleteAllowlistUserIDs: []int64{2, 4}, ForcePushAllowlistUserIDs: []int64{4}}
	got, kept = raiseBitbucketRule(open, want, restricted)
	assert.Empty(t, kept)
	assert.True(t, got.CanPush)
	assert.True(t, got.EnableWhitelist)
	assert.Equal(t, []int64{3}, got.WhitelistUserIDs)
	assert.Equal(t, []int64{3, 4}, got.MergeWhitelistUserIDs)

	// applying the rule to admins too stays
	admins := &git_model.ProtectedBranch{RuleName: "main", ApplyToAdmins: true}
	got, _ = raiseBitbucketRule(admins, &git_model.ProtectedBranch{RuleName: "main", CanPush: true}, &BitbucketImportItem{})
	assert.True(t, got.ApplyToAdmins)

	// pull requests only after read-only: merging stays restricted
	got, kept = raiseBitbucketRule(have, &git_model.ProtectedBranch{RuleName: "main", CanPush: true, EnableWhitelist: true}, &BitbucketImportItem{})
	assert.True(t, got.EnableMergeWhitelist)
	assert.Equal(t, []int64{2, 3}, got.MergeWhitelistUserIDs)
	assert.Equal(t, []string{"merge"}, kept)

	// a rule that only carries conditions brings nothing else
	carrier := &BitbucketImportItem{}
	carrier.carrier = true
	got, kept = raiseBitbucketRule(have, &git_model.ProtectedBranch{RuleName: "main", CanPush: true, RequiredApprovals: 3}, carrier)
	assert.Empty(t, kept)
	assert.Equal(t, []int64{2}, got.DeleteAllowlistUserIDs)
	assert.EqualValues(t, 3, got.RequiredApprovals)
}
