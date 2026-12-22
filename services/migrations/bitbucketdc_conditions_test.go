// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"fmt"
	"testing"

	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	api "forgejo.org/modules/structs"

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
	kept.conditionsKept = true
	item := &BitbucketImportItem{}
	item.rules = []*BitbucketImportItem{kept}
	finishConditions([]*BitbucketImportItem{item})
	assert.Equal(t, BitbucketSkipped, item.Status)
	assert.Equal(t, "unmapped: the existing rule r-reused kept, the approval rules don't fit on it", item.Reason)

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

	assert.False(t, sameBitbucketRestrictions(want, have))
	assert.True(t, sameBitbucketRestrictions(&git_model.ProtectedBranch{RuleName: "main", DefaultBranchProtection: true, RequiredApprovals: 1}, have))
	assert.True(t, sameBitbucketRestrictions(&git_model.ProtectedBranch{RuleName: "main"}, have), "an imported rule never has the mark")
}
