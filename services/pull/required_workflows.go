// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	"context"

	"forgejo.org/models"
	actions_model "forgejo.org/models/actions"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/modules/log"
	"forgejo.org/modules/structs"
)

// RequiredWorkflowChecks returns the check contexts of the required workflows that apply to pr and their worst state,
// "" when none applies. The state comes from the runs of each workflow for the head commit, never from commit
// statuses, which a repository writer or a job token can post under any name; a workflow without a run is pending.
func RequiredWorkflowChecks(ctx context.Context, pr *issues_model.PullRequest) ([]string, structs.CommitStatusState, error) {
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return nil, "", err
	}
	rws, err := actions_model.MatchRequiredWorkflows(ctx, pr.BaseRepo, pr.BaseBranch)
	if err != nil || len(rws) == 0 {
		return nil, "", err
	}
	contexts := make([]string, 0, len(rws))
	for _, rw := range rws {
		contexts = append(contexts, rw.CheckContext())
	}
	sha, err := issues_model.PullHeadCommitID(ctx, pr)
	if err != nil {
		log.Warn("RequiredWorkflowChecks: head of %-v: %v", pr, err)
		return contexts, structs.CommitStatusPending, nil
	}
	state := structs.CommitStatusSuccess
	for _, rw := range rws {
		run, err := actions_model.GetLatestRequiredWorkflowRun(ctx, pr.BaseRepoID, rw.ID, sha)
		if err != nil {
			return nil, "", err
		}
		s := structs.CommitStatusPending
		if run != nil {
			s = requiredRunState(run.Status)
		}
		if s.NoBetterThan(state) {
			state = s
		}
	}
	return contexts, state, nil
}

func requiredRunState(status actions_model.Status) structs.CommitStatusState {
	switch status {
	case actions_model.StatusSuccess, actions_model.StatusSkipped:
		return structs.CommitStatusSuccess
	case actions_model.StatusFailure, actions_model.StatusCancelled:
		return structs.CommitStatusFailure
	case actions_model.StatusWaiting, actions_model.StatusRunning, actions_model.StatusBlocked:
		return structs.CommitStatusPending
	}
	return structs.CommitStatusError
}

// requiredWorkflowsVeto passes a merge of pr that a required workflow blocks to veto. It has no admin exemption:
// the workflows belong to the organization or the instance, not to the repository.
func requiredWorkflowsVeto(ctx context.Context, pr *issues_model.PullRequest, veto func(*git_model.ProtectedBranch, error) bool) (bool, error) {
	_, state, err := RequiredWorkflowChecks(ctx, pr)
	if err != nil || state == "" || state.IsSuccess() {
		return true, err
	}
	pb := &git_model.ProtectedBranch{RepoID: pr.BaseRepoID, Repo: pr.BaseRepo, RuleName: "required workflows", ApplyToAdmins: true}
	return veto(pb, models.ErrDisallowedToMerge{Check: VetoStatusChecks, Reason: "Not all required workflows successful"}), nil
}
