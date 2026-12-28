// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"forgejo.org/models"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	asymkey_service "forgejo.org/services/asymkey"
)

// The checks a Veto names: a closed set, shown to users through literal locale keys.
const (
	VetoMerged                  = "merged"
	VetoClosed                  = "closed"
	VetoPermission              = "permission"
	VetoWorkInProgress          = "work_in_progress"
	VetoTitleRule               = "title_rule"
	VetoMergeStyle              = "merge_style"
	VetoNotMergeable            = "not_mergeable"
	VetoChecking                = "checking"
	VetoStatusChecks            = "status_checks"
	VetoHeadBranchMissing       = "head_branch_missing"
	VetoApprovals               = "approvals"
	VetoApprovalRules           = "approval_rules"
	VetoReviewLabels            = "review_labels"     // a review label requirement is not met
	VetoRequestedChanges        = "requested_changes" // Bitbucket's "needs work"
	VetoReviewRequests          = "review_requests"
	VetoOutdatedBranch          = "outdated_branch"
	VetoUnresolvedConversations = "unresolved_conversations"
	VetoIncompleteTasks         = "incomplete_tasks"
	VetoProtectedFiles          = "protected_files"
	VetoSigning                 = "signing"
	VetoDependencies            = "dependencies"
	VetoRulesFile               = "rules_file"        // the rules file of the target branch is invalid
	VetoRulesFileChange         = "rules_file_change" // the pull request changes the rules file to an invalid one
	VetoMergeQueue              = "merge_queue"       // the pull request is in a merge queue
)

// ErrInMergeQueue refuses a merge of a pull request in the merge queue of branch other than the queue's own
func ErrInMergeQueue(branch string) error {
	return models.ErrDisallowedToMerge{Check: VetoMergeQueue, Reason: "The pull request is in the merge queue of " + branch + "; remove it first"}
}

// IsErrInMergeQueue reports whether err is an ErrInMergeQueue
func IsErrInMergeQueue(err error) bool {
	var disallowed models.ErrDisallowedToMerge
	return errors.As(err, &disallowed) && disallowed.Check == VetoMergeQueue
}

// Veto is a check that blocks a merge.
type Veto struct {
	Check   string // one of the Veto* keys
	Message string // in English, may hold names from the branch rules
}

// MergeVetoes returns every check that blocks doer from merging pr with style ("" for the style the merge box offers
// first), in the order CheckPullMergeable runs them, which refuses with the first one. A rule that doesn't apply to
// admins still vetoes: a force merge is a choice of its own.
func MergeVetoes(ctx context.Context, doer *user_model.User, perm *access_model.Permission, pr *issues_model.PullRequest, style repo_model.MergeStyle) ([]Veto, error) {
	if style == "" {
		if err := pr.LoadBaseRepo(ctx); err != nil {
			return nil, err
		}
		policy, err := MergeStylesOf(ctx, pr.BaseRepo, pr.BaseBranch)
		if err != nil {
			return nil, err
		}
		style = policy.Default // "" if no style is allowed, which vetoes
	}
	vetoes := []Veto{}
	codeReader := perm.CanRead(unit.TypeCode)
	err := mergeChecks(ctx, doer, perm, pr, MergeCheckTypeGeneral, false, style, func(err error) bool {
		v := vetoOf(err)
		var disallowed models.ErrDisallowedToMerge
		if codeReader && errors.As(err, &disallowed) && disallowed.Details != "" {
			v.Message += ": " + disallowed.Details
		}
		if !slices.Contains(vetoes, v) { // the same check can fail under several rules
			vetoes = append(vetoes, v)
		}
		return true
	})
	if err != nil {
		return nil, err // never a partial list
	}
	return vetoes, nil
}

func vetoOf(err error) Veto {
	var disallowed models.ErrDisallowedToMerge
	var style models.ErrInvalidMergeStyle
	switch {
	case errors.Is(err, ErrHasMerged):
		return Veto{VetoMerged, "The pull request is already merged"}
	case errors.Is(err, ErrIsClosed):
		return Veto{VetoClosed, "The pull request is closed"}
	case errors.As(err, &disallowed) && disallowed.Check != "":
		return Veto{disallowed.Check, disallowed.Reason}
	case errors.Is(err, ErrUserNotAllowedToMerge):
		return Veto{VetoPermission, "You are not allowed to merge this pull request"}
	case errors.Is(err, ErrIsWorkInProgress):
		return Veto{VetoWorkInProgress, "Work in progress pull requests cannot be merged"}
	case git_model.IsErrPRTitleRule(err):
		return Veto{VetoTitleRule, err.Error()}
	case errors.As(err, &style):
		msg := fmt.Sprintf("The merge style %q is not allowed", style.Style)
		if style.Rules != "" {
			msg += " by " + style.Rules
		}
		return Veto{VetoMergeStyle, msg}
	case errors.Is(err, ErrNotMergeableState):
		return Veto{VetoNotMergeable, "The pull request has conflicts or has not been checked yet"}
	case errors.Is(err, ErrIsChecking):
		return Veto{VetoChecking, "The pull request is being checked for conflicts"}
	case asymkey_service.IsErrWontSign(err):
		return Veto{VetoSigning, "The branch rules require signed commits, but this merge would not be signed"}
	case errors.Is(err, ErrDependenciesLeft):
		return Veto{VetoDependencies, "The pull request is blocked by an open dependency"}
	}
	return Veto{"", err.Error()} // unreachable: mergeChecks vetoes only with the errors above
}
