// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package mergequeue

import (
	"context"
	"errors"

	"forgejo.org/models"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	access_model "forgejo.org/models/perm/access"
	pull_model "forgejo.org/models/pull"
	quota_model "forgejo.org/models/quota"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/log"
	"forgejo.org/modules/util"
	pull_service "forgejo.org/services/pull"
	shared "forgejo.org/services/shared/mergequeue"
)

// AddStack adds the pull requests of the stack of pr, from the bottom up to pr, to the merge queue of the base branch
// of the stack for doer, one after the other in that order. expected lists them as the client saw them, from the
// bottom (see pull_service.StackChain). Each must pass the merge checks as if it targeted the base branch, with the
// head the client saw, or nothing is added: the first failure is pull_service.ErrStackMerge.
//
// Every pull request but the bottom one keeps its target, the head branch of the one below it, while queued: it is
// tested on top of the entry ahead with only its own commits when that one is squash- or rebase-merged, retargeted to
// the base branch right after that one merges, and leaves the queue (ReasonStackParent) when that one leaves it
// unmerged.
func AddStack(ctx context.Context, doer *user_model.User, perm *access_model.Permission, pr *issues_model.PullRequest, style repo_model.MergeStyle, deleteBranch bool, expected []pull_service.StackHead) error {
	// the queue merges as the user who added it, and access token identities and the Actions user are no users
	if doer == nil || doer.ID <= 0 {
		return util.ErrPermissionDenied
	}
	chain, err := pull_service.StackChain(ctx, pr, expected)
	if err != nil {
		return err
	}
	bottom := chain[0]
	if err := bottom.LoadBaseRepo(ctx); err != nil {
		return err
	}
	rule, err := Rule(ctx, bottom)
	if err != nil {
		return err
	} else if rule == nil {
		return ErrNotRequired
	}
	style = queueStyle(rule, style)
	// fast-forward only can't be combined with the pull requests ahead
	if style != repo_model.MergeStyleMerge && style != repo_model.MergeStyleRebase && style != repo_model.MergeStyleRebaseMerge && style != repo_model.MergeStyleSquash {
		return models.ErrInvalidMergeStyle{ID: bottom.BaseRepoID, Style: style}
	}
	if l, err := quota_model.GetPersonalRepoLimit(ctx, bottom.BaseRepo.OwnerID); err != nil {
		return err
	} else if l.Reached() {
		return quota_model.ErrPersonalRepoLimit{PersonalRepoLimit: l, OwnerID: bottom.BaseRepo.OwnerID}
	}
	for _, p := range chain {
		if err := refuseQueued(ctx, p); err != nil {
			return pull_service.ErrStackMerge{Index: p.Index, Err: err}
		}
	}
	if err := pull_service.CheckStackPulls(ctx, doer, perm, chain, expected, style); err != nil {
		return err
	}

	// one transaction: the entries are consecutive and either all queued or none
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		for i, p := range chain {
			e := &pull_model.MergeQueueEntry{
				RepoID:       bottom.BaseRepoID,
				BaseBranch:   bottom.BaseBranch,
				PullID:       p.ID,
				MergeStyle:   style,
				DeleteBranch: deleteBranch,
				HeadCommitID: expected[i].HeadCommitID,
				EnqueuedByID: doer.ID,
			}
			if i > 0 {
				e.StackParentID, e.StackParentHead = chain[i-1].ID, expected[i-1].HeadCommitID
			}
			if err := pull_model.AddToMergeQueue(ctx, e); err != nil {
				return pull_service.ErrStackMerge{Index: p.Index, Err: err}
			}
			if _, err := issues_model.CreateAutoMergeComment(ctx, issues_model.CommentTypePRAddedToMergeQueue, p, doer, issues_model.AutoMergeInfo{}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	shared.Trigger(bottom.BaseRepoID, bottom.BaseBranch)
	return nil
}

// stackTarget decides how it, stacked on the pull request StackParentID, stands: it.target is what it merges as (a
// copy that targets the branch of the queue while it still targets the head branch of the one below), it.parent that
// pull request and it.parentMerged whether it merged. A stacked pull request whose parent merged is retargeted to the
// branch, if that did not happen yet (a pass that stopped between the two). It returns why it must leave, "" if it may
// stay.
func (p *pass) stackTarget(it *item) (string, error) {
	parent, err := issues_model.GetPullRequestByID(p.ctx, it.StackParentID)
	if issues_model.IsErrPullRequestNotExist(err) {
		return ReasonStackParent, nil
	} else if err != nil {
		return "", err
	}
	it.parent = parent
	if parent.HasMerged {
		// only a merge into the branch of the queue brings its commits there; merged anywhere else, it left the stack
		if parent.BaseRepoID != p.repo.ID || parent.BaseBranch != p.branch || parent.MergedCommitID == "" {
			return ReasonStackParent, nil
		}
		if in, err := p.gitRepo.IsCommitInBranch(parent.MergedCommitID, p.branch); err != nil || !in {
			if err != nil {
				log.Warn("Merge queue of %s in %-v: is %s of %-v in it: %v", p.branch, p.repo, parent.MergedCommitID, parent, err)
			}
			return ReasonStackParent, nil
		}
		it.parentMerged = true
		if it.pr.BaseBranch == p.branch {
			return "", nil
		}
		if !p.retarget(it, parent) {
			return ReasonStackRetarget, nil
		}
		return "", nil
	}
	if it.pr.BaseBranch != p.branch && it.pr.BaseBranch == parent.HeadBranch && parent.HeadRepoID == it.pr.BaseRepoID {
		it.target = pull_service.StackTarget(it.pr, p.branch)
	}
	return "", nil
}

// stackOrphans splits live, in queue order, into the entries that stay and those stacked on a pull request that is
// neither ahead of them nor merged: it left the queue, so they must too. An orphan orphans the entries stacked on it.
func stackOrphans(live []*item) (kept, orphans []*item) {
	ahead := make(map[int64]bool, len(live))
	kept = live[:0:0]
	for _, it := range live {
		if it.StackParentID != 0 && !ahead[it.StackParentID] && !it.parentMerged {
			orphans = append(orphans, it)
			continue
		}
		ahead[it.PullID] = true
		kept = append(kept, it)
	}
	return kept, orphans
}

// retargetStacked retargets the entries of rest stacked on merged, which the queue just merged, to the branch, so
// they merge into it after it
func (p *pass) retargetStacked(rest []*item, merged *item) {
	for _, it := range rest {
		if it.StackParentID != merged.PullID || it.pr.BaseBranch == p.branch {
			continue
		}
		// if it fails, so does its merge while it targets the other branch; the next pass retries, then removes it
		if p.retarget(it, merged.pr) {
			it.parentMerged = true
		}
	}
}

// retarget retargets it, whose parent merged, to the branch and reports whether it targets it now
func (p *pass) retarget(it *item, parent *issues_model.PullRequest) bool {
	pr, err := pull_service.RetargetStackPull(p.ctx, it.doer, it.pr, parent, p.branch)
	if errors.Is(err, pull_service.ErrIsChecking) { // retargeted, but its conflict check is still running
		pr, err = issues_model.GetPullRequestByID(p.ctx, it.PullID)
	}
	if err == nil && pr.BaseBranch != p.branch {
		err = pull_service.ErrStackChanged
	}
	if err != nil {
		log.Warn("Merge queue of %s in %-v: retargeting %-v: %v", p.branch, p.repo, it.pr, err)
		return false
	}
	if err := pr.LoadIssue(p.ctx); err != nil {
		log.Error("LoadIssue: %v", err)
		return false
	}
	pr.BaseRepo = p.repo
	it.pr, it.target = pr, pr
	return true
}

// refuseQueued refuses to add pr to a queue again (CheckPullMergeable would refuse it as a merge outside the queue)
func refuseQueued(ctx context.Context, pr *issues_model.PullRequest) error {
	if e, err := pull_model.GetMergeQueueEntryByPullID(ctx, pr.ID); err != nil {
		return err
	} else if e != nil {
		return pull_model.ErrAlreadyInMergeQueue{PullID: pr.ID}
	}
	return nil
}
