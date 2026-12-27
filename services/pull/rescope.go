// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	"context"
	"slices"
	"strings"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	issue_service "forgejo.org/services/issue"
)

// baseDismissMode reports whether a rule of the base branch of pr dismisses stale approvals and the mode that
// applies (see git_model.StrictestDismissMode).
func baseDismissMode(ctx context.Context, pr *issues_model.PullRequest) (dismiss bool, mode string, err error) {
	rules, err := git_model.GetPullRequestRules(ctx, pr.BaseRepoID, pr.BaseBranch)
	if err != nil {
		return false, "", err
	}
	dismiss, mode = git_model.StrictestDismissMode(rules)
	return dismiss, mode, nil
}

// approvalDismissed decides whether an update of a pull request dismisses an approval under a rule's
// DismissStaleApprovalsMode. headMoved is true for a push to the source branch, stale when the approval's diff changed,
// and ownsChangedFile reports whether its reviewer owns a file whose diff changed (only called in code owners mode).
func approvalDismissed(mode string, headMoved, stale bool, ownsChangedFile func() bool) bool {
	switch mode {
	case git_model.DismissApprovalsAlways:
		return headMoved || stale
	case git_model.DismissApprovalsCodeOwners:
		return stale && ownsChangedFile()
	default:
		return stale
	}
}

// dismissOnUpdate dismisses the approvals of pr that the rules of its base branch drop after an update: a push to
// the source branch (headMoved) or a move of its merge base, unless approvals is false, and marks the review label
// votes stale that the same rule drops (positive votes only) or that reset on push (markStaleVotes). The stale flags
// must be up to date. gitRepo holds the base repository's objects (nil opens it), mergeBase and head are the pull
// request's current ones.
func dismissOnUpdate(ctx context.Context, doer *user_model.User, pr *issues_model.PullRequest, gitRepo *git.Repository, mergeBase, head string, env []string, headMoved, approvals bool) {
	dismiss, mode, err := baseDismissMode(ctx, pr)
	if err != nil {
		log.Error("%-v GetMatchedProtectedBranchRules: %v", pr, err)
		return
	}
	votes, err := issues_model.FindLiveReviewLabelVotes(ctx, pr.IssueID)
	if err != nil {
		log.Error("%-v FindLiveReviewLabelVotes: %v", pr, err)
		return
	}
	var labels map[int64]*issues_model.ReviewLabel
	if len(votes) > 0 {
		labelIDs := make([]int64, 0, len(votes))
		for _, v := range votes {
			labelIDs = append(labelIDs, v.LabelID)
		}
		if labels, err = issues_model.GetReviewLabelsByIDs(ctx, labelIDs); err != nil {
			log.Error("%-v GetReviewLabelsByIDs: %v", pr, err)
			return
		}
		// hardening: only the label itself makes a vote of 0 or below stale, the rule only positive ones
		votes = slices.DeleteFunc(votes, func(v *issues_model.ReviewLabelVote) bool {
			l := labels[v.LabelID]
			return l == nil || !l.ResetOnPush && !(dismiss && v.Value > 0)
		})
	}
	approvals = approvals && dismiss
	if !approvals && len(votes) == 0 {
		return
	}
	if len(votes) > 0 || mode == git_model.DismissApprovalsCodeOwners {
		if err := pr.LoadBaseRepo(ctx); err != nil {
			log.Error("%-v LoadBaseRepo: %v", pr, err)
			return
		}
		if gitRepo == nil {
			if gitRepo, err = gitrepo.OpenRepository(ctx, pr.BaseRepo); err != nil {
				log.Error("%-v OpenRepository: %v", pr, err)
				return
			}
			defer gitRepo.Close()
		}
		if head == "" {
			if head, err = gitRepo.GetRefCommitID(pr.GetGitRefName()); err != nil {
				log.Error("%-v head: %v", pr, err)
				votes = nil // without the head nothing is known to be stale
			}
		}
	}
	var owners *codeOwnerCheck
	if dismiss && mode == git_model.DismissApprovalsCodeOwners {
		owners = &codeOwnerCheck{pr: pr, gitRepo: gitRepo, mergeBase: mergeBase, head: head, env: env}
	}
	if approvals {
		if err := dismissApprovalReviewsWhere(ctx, doer, pr, func(r *issues_model.Review) bool {
			// an approval of the new head itself saw everything there is
			return approvalDismissed(mode, headMoved && r.CommitID != head, r.Stale, func() bool { return owners.ownsChangedFile(ctx, r) })
		}); err != nil {
			log.Error("DismissApprovalReviews: %v", err)
		}
	}
	if err := markStaleVotes(ctx, gitRepo, votes, labels, mergeBase, head, env, headMoved, dismiss, mode, owners); err != nil {
		log.Error("%-v markStaleVotes: %v", pr, err)
	}
}

// markStaleVotes marks the votes stale for good that an update makes stale: a vote of a label that resets on push
// once the head moved past its commit, and a positive vote the dismiss stale approvals rule would drop if it were an
// approval (the stale flag of an approval or rejection that isn't dismissed, else its diff is checked like
// refreshReviewStaleness does, once per distinct reviewed merge base and commit). Dismissed and superseded votes are
// marked too, so neither restoring a review nor deleting a newer one brings them back.
func markStaleVotes(ctx context.Context, gitRepo *git.Repository, votes []*issues_model.ReviewLabelVote, labels map[int64]*issues_model.ReviewLabel, mergeBase, head string, env []string, headMoved, dismiss bool, mode string, owners *codeOwnerCheck) error {
	if len(votes) == 0 {
		return nil
	}
	reviewIDs := make([]int64, 0, len(votes))
	for _, v := range votes {
		reviewIDs = append(reviewIDs, v.ReviewID)
	}
	reviews, err := db.GetByIDs(ctx, "id", reviewIDs, &issues_model.Review{})
	if err != nil {
		return err
	}
	diffStale := map[string]bool{}
	var ids []int64
	for _, v := range votes {
		r := reviews[v.ReviewID]
		if r == nil {
			continue
		}
		moved := headMoved && v.CommitID != head
		stale := moved && labels[v.LabelID].ResetOnPush
		if !stale && dismiss && v.Value > 0 {
			changed := r.Stale
			if r.Dismissed || r.Type != issues_model.ReviewTypeApprove && r.Type != issues_model.ReviewTypeReject {
				key := r.MergeBase + ":" + r.CommitID
				var ok bool
				if changed, ok = diffStale[key]; !ok {
					changed = true // fail closed
					if mergeBase != "" && r.MergeBase != "" {
						if differs, err := gitRepo.CheckIfDiffDiffers(r.MergeBase, r.CommitID, mergeBase, head, env); err != nil {
							log.Error("CheckIfDiffDiffers: %v", err)
						} else {
							changed = differs
						}
					}
					diffStale[key] = changed
				}
			}
			stale = approvalDismissed(mode, moved, changed, func() bool { return owners.ownsChangedFile(ctx, r) })
		}
		if stale {
			ids = append(ids, v.ID)
		}
	}
	return issues_model.MarkReviewLabelVotesStale(ctx, ids)
}

// codeOwnerCheck tells whether the reviewer of an approval owns a file whose diff changed since the approval: they
// are named for it in the CODEOWNERS file of the base branch, or approve for an approval rule of a matching branch
// rule whose paths cover it (any approver for a rule that lists none). Anything it can't decide counts as owned
// (fail closed: the approval goes).
type codeOwnerCheck struct {
	pr                    *issues_model.PullRequest
	gitRepo               *git.Repository
	mergeBase, head       string
	env                   []string
	loaded                bool
	owners                *issues_model.CodeOwners
	approvalRules         []*git_model.ApprovalRule
	truncated, loadFailed bool
}

func (c *codeOwnerCheck) load(ctx context.Context) {
	c.loaded = true
	commit, err := c.gitRepo.GetCommit(git.BranchPrefix + c.pr.BaseBranch)
	if err != nil {
		log.Error("%-v base commit: %v", c.pr, err)
		c.loadFailed = true
		return
	}
	if c.owners, c.truncated, err = issue_service.LoadCodeOwnerRules(ctx, c.pr.BaseRepo.OwnerID, commit); err != nil {
		log.Error("%-v LoadCodeOwnerRules: %v", c.pr, err)
		c.loadFailed = true
		return
	}
	pbs, err := git_model.GetPullRequestRules(ctx, c.pr.BaseRepoID, c.pr.BaseBranch)
	if err != nil {
		log.Error("%-v GetMatchedProtectedBranchRules: %v", c.pr, err)
		c.loadFailed = true
		return
	}
	for _, pb := range pbs {
		rules, err := pb.ApprovalRules(ctx)
		if err != nil {
			log.Error("%-v GetApprovalRules: %v", c.pr, err)
			c.loadFailed = true
			return
		}
		// a rule that only requests reviews (count 0) counts no approval
		c.approvalRules = append(c.approvalRules, slices.DeleteFunc(rules, func(r *git_model.ApprovalRule) bool { return r.RequiredCount == 0 })...)
	}
}

func (c *codeOwnerCheck) ownsChangedFile(ctx context.Context, review *issues_model.Review) bool {
	if review.MergeBase == "" || c.mergeBase == "" || c.head == "" {
		return true
	}
	paths, all, err := c.gitRepo.DiffDiffersPaths(review.MergeBase, review.CommitID, c.mergeBase, c.head, c.env)
	if err != nil {
		log.Error("DiffDiffersPaths: %v", err)
		return true
	}
	if all {
		return true
	}
	if len(paths) == 0 {
		return false
	}
	if !c.loaded {
		c.load(ctx)
	}
	if c.loadFailed || c.truncated || c.owners.ErrorLine != 0 {
		return true
	}

	budget := git_model.NewPathMatchBudget()
	for _, rule := range c.approvalRules {
		if _, applies := filesInScope(rule, budget, paths); !applies {
			continue
		}
		if !rule.HasApprovers() {
			return true
		}
		if ok, err := rule.IsApprover(ctx, review.ReviewerID); err != nil || ok {
			return true
		}
	}

	if !budget.Take(paths, issue_service.CodeOwnerPatterns(c.owners.Rules)) {
		return true
	}
	var lines []*issues_model.CodeOwnerRule
	for _, p := range paths {
		lines = append(lines, issue_service.CodeOwnerRulesOfFile(c.owners.Rules, p)...)
	}
	if len(lines) == 0 {
		return false
	}
	if err := review.LoadReviewer(ctx); err != nil {
		log.Error("LoadReviewer: %v", err)
		return true
	}
	people := []*user_model.User{review.Reviewer}
	teamsOf, err := approverTeams(ctx, lines, people)
	if err != nil {
		log.Error("approverTeams: %v", err)
		return true
	}
	for _, line := range lines {
		if lineApprovers(line, people, teamsOf)[review.ReviewerID] {
			return true
		}
	}
	return false
}

// sameTree reports whether the two commits have the same tree.
func sameTree(ctx context.Context, repoPath, a, b string) bool {
	trees, _, err := git.NewCommand(ctx, "rev-parse").AddDynamicArguments(a+"^{tree}", b+"^{tree}").RunStdString(&git.RunOpts{Dir: repoPath})
	f := strings.Fields(trees)
	return err == nil && len(f) == 2 && f[0] == f[1]
}

// recordTargetRescope adds a timeline entry when a push moved the target branch of pr from oldTarget to newTarget
// and that changed the pull request's commits (its head minus the target): the target took some over, or a force
// push dropped some. It reads the push's own commits, not the stored merge base, so quick pushes in a row each get
// their own entry. A pull request whose head the target now holds is merged, so it gets no entry.
func recordTargetRescope(ctx context.Context, doer *user_model.User, pr *issues_model.PullRequest, oldTarget, newTarget string) {
	if err := pr.LoadBaseRepo(ctx); err != nil {
		log.Error("%-v LoadBaseRepo: %v", pr, err)
		return
	}
	empty := git.ObjectFormatFromName(pr.BaseRepo.ObjectFormatName).EmptyObjectID().String()
	if oldTarget == "" || newTarget == "" || oldTarget == empty || newTarget == empty || oldTarget == newTarget {
		return
	}
	gitRepo, err := gitrepo.OpenRepository(ctx, pr.BaseRepo)
	if err != nil {
		log.Error("%-v OpenRepository: %v", pr, err)
		return
	}
	defer gitRepo.Close()
	head, err := gitRepo.GetRefCommitID(pr.GetGitRefName())
	if err != nil {
		log.Error("%-v head: %v", pr, err)
		return
	}
	if err := git.NewCommand(ctx, "merge-base", "--is-ancestor").AddDynamicArguments(head, newTarget).Run(&git.RunOpts{Dir: gitRepo.Path}); err == nil {
		return
	}
	var data issues_model.PushActionContent
	data.AddedCommitIDs, data.RemovedCommitIDs, data.More, err = gitRepo.TargetRescopedCommits(head, oldTarget, newTarget, maxRescopedCommits, nil)
	if err != nil {
		log.Error("%-v TargetRescopedCommits: %v", pr, err)
		return
	}
	if len(data.AddedCommitIDs) == 0 && len(data.RemovedCommitIDs) == 0 {
		return
	}
	content, err := json.Marshal(data)
	if err != nil {
		log.Error("json.Marshal: %v", err)
		return
	}
	if err := pr.LoadIssue(ctx); err != nil {
		log.Error("%-v LoadIssue: %v", pr, err)
		return
	}
	if _, err := issues_model.CreateComment(ctx, &issues_model.CreateCommentOptions{
		Type:    issues_model.CommentTypePullRequestRescoped,
		Doer:    doer,
		Repo:    pr.BaseRepo,
		Issue:   pr.Issue,
		NewRef:  pr.BaseBranch,
		Content: string(content),
	}); err != nil {
		log.Error("%-v CreateComment: %v", pr, err)
	}
}
