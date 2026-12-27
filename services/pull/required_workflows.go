// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	"context"
	"fmt"

	"forgejo.org/models"
	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	unit_model "forgejo.org/models/unit"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"
	"forgejo.org/modules/structs"
	actions_service "forgejo.org/services/actions"

	"xorm.io/builder"
)

// RequiredWorkflowCheck is the state of one required workflow of a pull request.
type RequiredWorkflowCheck struct {
	Context string // the check name its jobs report under
	State   structs.CommitStatusState
	Reason  string // why no run can exist (actions_service.RequiredReason*), "" otherwise
	RunLink string // the run that decided State, "" without one
}

// RequiredWorkflowChecks returns the required workflows that apply to pr and their worst state, "" when none applies.
// The state comes from the run of each workflow for this pull request at its head commit, with the file read at the
// commit the workflow's ref names now (and checked again as for a run), never from commit statuses, which a repository writer or a job token can post
// under any name; a workflow without such a run is pending, or failed with a reason when no run can exist. The result
// is cached for the request.
func RequiredWorkflowChecks(ctx context.Context, pr *issues_model.PullRequest) ([]*RequiredWorkflowCheck, structs.CommitStatusState, error) {
	type result struct {
		checks []*RequiredWorkflowCheck
		state  structs.CommitStatusState
	}
	// keyed by the base branch too: the checks of a pull request can run on a copy that targets another branch
	r, err := cache.GetWithContextCache(ctx, "required_workflow_checks", fmt.Sprintf("%d:%s", pr.ID, pr.BaseBranch), func() (result, error) {
		checks, state, err := requiredWorkflowChecks(ctx, pr)
		return result{checks, state}, err
	})
	return r.checks, r.state, err
}

func requiredWorkflowChecks(ctx context.Context, pr *issues_model.PullRequest) ([]*RequiredWorkflowCheck, structs.CommitStatusState, error) {
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return nil, "", err
	}
	rws, err := actions_model.MatchRequiredWorkflows(ctx, pr.BaseRepo, pr.BaseBranch)
	if err != nil || len(rws) == 0 {
		return nil, "", err
	}
	actionsOff := unit_model.TypeActions.UnitGlobalDisabled() || !pr.BaseRepo.UnitEnabled(ctx, unit_model.TypeActions)
	sha, err := issues_model.PullHeadCommitID(ctx, pr)
	if err != nil {
		log.Warn("RequiredWorkflowChecks: head of %-v: %v", pr, err)
		sha = ""
	}
	// a run from before the pull request last changed its base branch doesn't count
	baseChange := &issues_model.Comment{}
	if _, err := db.GetEngine(ctx).Where(builder.Eq{"issue_id": pr.IssueID, "type": issues_model.CommentTypeChangeTargetBranch}).
		Cols("created_unix").Desc("id").Get(baseChange); err != nil {
		return nil, "", err
	}

	repos := map[int64]*git.Repository{}
	defer func() {
		for _, r := range repos {
			r.Close()
		}
	}()
	checks := make([]*RequiredWorkflowCheck, 0, len(rws))
	state := structs.CommitStatusSuccess
	for _, rw := range rws {
		c := &RequiredWorkflowCheck{Context: rw.CheckContext(), State: structs.CommitStatusPending}
		checks = append(checks, c)
		if actionsOff {
			c.State, c.Reason = structs.CommitStatusFailure, actions_service.RequiredReasonActionsDisabled
		} else if commit, _, err := actions_service.ResolveRequiredWorkflow(ctx, rw, repos); err != nil {
			log.Warn("RequiredWorkflowChecks: required workflow %d: %v", rw.ID, err)
			c.State, c.Reason = structs.CommitStatusFailure, actions_service.RequiredWorkflowReason(err)
		} else if sha != "" {
			run, err := actions_model.GetLatestRequiredWorkflowRun(ctx, pr.ID, rw.ID, sha, commit.ID.String(), pr.BaseBranch, baseChange.CreatedUnix)
			if err != nil {
				return nil, "", err
			}
			if run != nil {
				c.State = requiredRunState(run.Status)
				if err := run.LoadRepo(ctx); err == nil {
					c.RunLink = run.Link()
				}
			}
		}
		if c.State.NoBetterThan(state) {
			state = c.State
		}
	}
	return checks, state, nil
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
// the workflows belong to the organization, not to the repository.
func requiredWorkflowsVeto(ctx context.Context, pr *issues_model.PullRequest, veto func(*git_model.ProtectedBranch, error) bool) (bool, error) {
	_, state, err := RequiredWorkflowChecks(ctx, pr)
	if err != nil || state == "" || state.IsSuccess() {
		return true, err
	}
	pb := &git_model.ProtectedBranch{RepoID: pr.BaseRepoID, Repo: pr.BaseRepo, RuleName: "required workflows", ApplyToAdmins: true}
	return veto(pb, models.ErrDisallowedToMerge{Check: VetoStatusChecks, Reason: "Not all required workflows successful"}), nil
}
