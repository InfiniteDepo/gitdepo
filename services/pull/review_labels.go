// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	"context"
	"fmt"
	"slices"
	"strings"

	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/git"
)

// CountedVote is a current review label vote that counts.
type CountedVote struct {
	Voter *user_model.User
	Value int
}

// FormattedValue returns the value with its sign.
func (v CountedVote) FormattedValue() string {
	return issues_model.FormatValue(v.Value)
}

// LabelVotes are the counted votes of a review label on a pull request, oldest first.
type LabelVotes struct {
	Label *issues_model.ReviewLabel
	Votes []CountedVote
}

// CountedReviewLabelVotes returns every review label of the pull request's base repository with the current votes
// that count now: of an active user that isn't the poster and whose review wasn't dismissed and that isn't stale, on
// a label that resets on push given for the head of the pull request, and a positive vote given for the head too when
// a rule of the base branch dismisses stale approvals always. A positive vote counts while its voter may still vote
// the value (issues_model.ReviewLabel.Allows); a vote at or below the label's minimum keeps counting whatever access
// its voter has now, until it is dismissed or its voter is deactivated or prohibited from login. A vote above the
// label's maximum doesn't count, one below its minimum counts as the minimum (the veto). Computed once per request
// and head.
func CountedReviewLabelVotes(ctx context.Context, pr *issues_model.PullRequest) ([]*LabelVotes, error) {
	if err := pr.LoadIssue(ctx); err != nil {
		return nil, err
	}
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return nil, err
	}
	labels, err := issues_model.GetReviewLabels(ctx, pr.BaseRepo)
	if err != nil || len(labels) == 0 {
		return nil, err
	}
	head, err := issues_model.PullHeadCommitID(ctx, pr)
	if git.IsErrNotExist(err) {
		head = "" // no head: votes that need to be given for the head don't count
	} else if err != nil {
		return nil, err
	}
	return cache.GetWithContextCache(ctx, "review_label_votes", fmt.Sprintf("%d:%s", pr.ID, head), func() ([]*LabelVotes, error) {
		dismiss, mode, err := baseDismissMode(ctx, pr)
		if err != nil {
			return nil, err
		}
		resetAll := dismiss && mode == git_model.DismissApprovalsAlways
		votes, err := issues_model.GetCurrentReviewLabelVotes(ctx, pr.IssueID)
		if err != nil {
			return nil, err
		}
		voterIDs := make([]int64, 0, len(votes))
		for _, v := range votes {
			voterIDs = append(voterIDs, v.VoterID)
		}
		voters, err := user_model.GetUserByIDs(ctx, voterIDs)
		if err != nil {
			return nil, err
		}
		voters = slices.DeleteFunc(voters, func(u *user_model.User) bool {
			return !u.IsActive || u.ProhibitLogin || pr.Issue.IsPoster(u.ID)
		})
		rights, err := issues_model.LoadVoterRights(ctx, labels, pr.BaseRepo, voters)
		if err != nil {
			return nil, err
		}
		result := make([]*LabelVotes, 0, len(labels))
		for _, l := range labels {
			lv := &LabelVotes{Label: l}
			for _, v := range votes {
				i := slices.IndexFunc(voters, func(u *user_model.User) bool { return u.ID == v.VoterID })
				if v.LabelID != l.ID || i < 0 || v.Value > l.MaxValue ||
					((l.ResetOnPush || resetAll && v.Value > 0) && (head == "" || v.CommitID != head)) {
					continue
				}
				value := max(v.Value, l.MinValue)
				if value <= l.MinValue || l.Allows(v.VoterID, rights[v.VoterID], value) { // hardening: vetoes stay
					lv.Votes = append(lv.Votes, CountedVote{Voter: voters[i], Value: value})
				}
			}
			result = append(result, lv)
		}
		return result, nil
	})
}

// ReviewLabelRequirementStatus is the status of a review label requirement of a protected branch rule.
type ReviewLabelRequirementStatus struct {
	git_model.ReviewLabelRequirement
	Missing   bool // no review label of the repository has the name
	NoHead    bool // the pull request has no head commit to check against
	Vetoed    bool
	Satisfied bool
}

// MinValueText returns the minimum value with its sign.
func (s *ReviewLabelRequirementStatus) MinValueText() string {
	return issues_model.FormatValue(s.MinValue)
}

// Reason says why the requirement is not met.
func (s *ReviewLabelRequirementStatus) Reason() string {
	switch {
	case s.NoHead:
		return fmt.Sprintf("The review label %q can't be checked: the pull request has no head commit", s.Label)
	case s.Missing:
		return fmt.Sprintf("The required review label %q does not exist", s.Label)
	case s.Vetoed:
		return fmt.Sprintf("The review label %q has a veto", s.Label)
	}
	return fmt.Sprintf("The review label %q needs a vote of %s", s.Label, s.MinValueText())
}

// EvaluateReviewLabelRequirements returns the status of every review label requirement of the protected branch rule
// that applies to the pull request: its label needs a counted vote of at least MinValue and no counted veto. A rule
// of an organization or a project only takes labels of the organization. A rule that ignores pusher approvals doesn't
// count positive votes of pushers (none while the pushers can't be told), their vetoes still count. Without a head
// commit every requirement is unmet.
func EvaluateReviewLabelRequirements(ctx context.Context, pb *git_model.ProtectedBranch, pr *issues_model.PullRequest) ([]*ReviewLabelRequirementStatus, error) {
	if len(pb.ReviewLabelRequirements) == 0 {
		return nil, nil
	}
	state, budget, err := pullState(ctx, pr)
	if git.IsErrNotExist(err) {
		statuses := make([]*ReviewLabelRequirementStatus, 0, len(pb.ReviewLabelRequirements))
		for _, r := range pb.ReviewLabelRequirements {
			statuses = append(statuses, &ReviewLabelRequirementStatus{ReviewLabelRequirement: r, NoHead: true})
		}
		return statuses, nil
	} else if err != nil {
		return nil, err
	}
	labels, err := CountedReviewLabelVotes(ctx, pr)
	if err != nil {
		return nil, err
	}
	var pushers issues_model.Pushers
	pushersUnknown := false
	if pb.IgnorePusherApprovals {
		block, err := PusherBlock(ctx, pb, pr)
		if err != nil {
			return nil, err
		}
		pushersUnknown = block != ""
		if pushers, err = issues_model.PullPushers(ctx, pr); err != nil {
			return nil, err
		}
	}
	var files []string
	if slices.ContainsFunc(pb.ReviewLabelRequirements, func(r git_model.ReviewLabelRequirement) bool { return r.PathPatterns != "" }) {
		info, err := cache.GetWithContextCache(ctx, "approval_rules_git", state+":false", func() (*pullGitInfo, error) {
			return loadPullGitInfo(ctx, pr, false)
		})
		if err != nil {
			return nil, err
		}
		files = info.files
	}
	statuses := make([]*ReviewLabelRequirementStatus, 0, len(pb.ReviewLabelRequirements))
	for _, r := range pb.ReviewLabelRequirements {
		if !r.AppliesTo(budget, files) {
			continue
		}
		s := &ReviewLabelRequirementStatus{ReviewLabelRequirement: r}
		i := slices.IndexFunc(labels, func(lv *LabelVotes) bool {
			return lv.Label.LowerName == strings.ToLower(r.Label) && (pb.OrgID == 0 || lv.Label.RepoID == 0)
		})
		if i < 0 {
			s.Missing = true
		} else {
			reached := r.MinValue == 0
			for _, v := range labels[i].Votes {
				s.Vetoed = s.Vetoed || labels[i].Label.IsVeto(v.Value)
				if v.Value > 0 && pb.IgnorePusherApprovals && (pushersUnknown || pushers[v.Voter.ID]) {
					continue
				}
				reached = reached || v.Value >= r.MinValue
			}
			s.Satisfied = reached && !s.Vetoed
		}
		statuses = append(statuses, s)
	}
	return statuses, nil
}
