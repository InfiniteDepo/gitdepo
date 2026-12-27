// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"forgejo.org/models"
	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	issue_service "forgejo.org/services/issue"
	notify_service "forgejo.org/services/notify"
)

const (
	// MaxStackSize is the most pull requests GetStack returns.
	MaxStackSize = 50
	// MaxMergeStackSize is the most pull requests MergeStack merges in one call.
	MaxMergeStackSize = 20
)

var (
	ErrStackChanged = errors.New("the stack changed")
	ErrStackTooLong = errors.New("the stack is too long to merge at once")
	// ErrStackBaseIsHead is returned when the target branch of the stack is the head branch of one of its pull requests.
	ErrStackBaseIsHead = errors.New("the target branch is the head branch of a pull request of the stack")

	// ErrStackRequiredWorkflows is returned for a stack of several pull requests into a base branch with required
	// workflows: they run for a pull request only once it targets that branch, so the pull requests merge one at a time.
	ErrStackRequiredWorkflows = errors.New("the target branch has required workflows: merge the pull requests one at a time")
	// ErrStackMergeQueue is returned when the target branch of the stack merges only through the merge queue.
	ErrStackMergeQueue = errors.New("the target branch requires the merge queue")

	// ErrStackRestacked is returned when Merge stack restacked a pull request onto the base branch and stopped before
	// merging it: its checks and reviews apply to the new head first.
	ErrStackRestacked = errors.New("the pull request was restacked onto the base branch")

	errRollback = errors.New("roll back the check")
)

// StackEntry is a pull request of a stack.
type StackEntry struct {
	PR          *issues_model.PullRequest
	ParentIndex int64 // 0 for the bottom pull request
	Depth       int
}

// Stack is a tree of open pull requests of one repository, each based on the head branch of its parent.
type Stack struct {
	BaseBranch string // the base branch of the bottom pull request
	Truncated  bool   // more than MaxStackSize pull requests
	Entries    []*StackEntry
}

// GetStack returns the stack of the open pull request pr: its ancestors from the bottom up, pr and its descendants
// depth-first by index. A parent is the only open pull request of the repository whose head branch is the base branch
// of its child; a parent that is ambiguous ends the chain. The stack has no entries when pr has no parent and no
// children.
func GetStack(ctx context.Context, pr *issues_model.PullRequest) (*Stack, error) {
	if err := pr.LoadIssue(ctx); err != nil {
		return nil, err
	}
	if pr.HasMerged || pr.Issue.IsClosed {
		return &Stack{}, nil
	}

	seen := map[int64]bool{pr.ID: true}
	truncated := false
	var ancestors []*issues_model.PullRequest // parent first
	for cur := pr; ; {
		prs, err := issues_model.GetUnmergedPullRequestsByHeadBranch(ctx, pr.BaseRepoID, cur.BaseBranch)
		if err != nil {
			return nil, err
		}
		var parent *issues_model.PullRequest
		n := 0
		for _, q := range prs {
			if q.CanBeStackParent() {
				parent = q
				n++
			}
		}
		if n != 1 || seen[parent.ID] {
			break
		}
		if len(ancestors)+1 >= MaxStackSize {
			truncated = true
			break
		}
		seen[parent.ID] = true
		ancestors = append(ancestors, parent)
		cur = parent
	}

	children := map[int64][]*issues_model.PullRequest{}
	count := len(ancestors) + 1
	for level := []*issues_model.PullRequest{pr}; len(level) > 0 && !truncated; {
		parents := map[string]*issues_model.PullRequest{}
		heads := make([]string, 0, len(level))
		for _, p := range level {
			if p.CanBeStackParent() {
				parents[p.HeadBranch] = p
				heads = append(heads, p.HeadBranch)
			}
		}
		if len(heads) == 0 {
			break
		}
		prs, err := issues_model.GetUnmergedPullRequestsByBranches(ctx, pr.BaseRepoID, heads)
		if err != nil {
			return nil, err
		}
		owners := map[string]int{} // open pull requests with this head branch
		for _, q := range prs {
			if q.CanBeStackParent() {
				owners[q.HeadBranch]++
			}
		}
		slices.SortFunc(prs, func(a, b *issues_model.PullRequest) int { return cmp.Compare(a.Index, b.Index) })
		level = nil
		for _, q := range prs {
			p := parents[q.BaseBranch]
			if p == nil || owners[q.BaseBranch] != 1 || seen[q.ID] {
				continue
			}
			if count >= MaxStackSize {
				truncated = true
				break
			}
			seen[q.ID] = true
			count++
			children[p.ID] = append(children[p.ID], q)
			level = append(level, q)
		}
	}

	if len(ancestors) == 0 && len(children[pr.ID]) == 0 {
		return &Stack{}, nil
	}

	stack := &Stack{Truncated: truncated, Entries: make([]*StackEntry, 0, count)}
	var parentIndex int64
	for _, a := range slices.Backward(ancestors) {
		stack.Entries = append(stack.Entries, &StackEntry{PR: a, ParentIndex: parentIndex, Depth: len(stack.Entries)})
		parentIndex = a.Index
	}
	var walk func(p *issues_model.PullRequest, parentIndex int64, depth int)
	walk = func(p *issues_model.PullRequest, parentIndex int64, depth int) {
		stack.Entries = append(stack.Entries, &StackEntry{PR: p, ParentIndex: parentIndex, Depth: depth})
		for _, c := range children[p.ID] {
			walk(c, p.Index, depth+1)
		}
	}
	walk(pr, parentIndex, len(ancestors))
	stack.BaseBranch = stack.Entries[0].PR.BaseBranch

	prs := make(issues_model.PullRequestList, len(stack.Entries))
	for i, e := range stack.Entries {
		prs[i] = e.PR
	}
	if _, err := prs.LoadIssues(ctx); err != nil {
		return nil, err
	}
	return stack, nil
}

// StackHead is a pull request of a stack and its head commit as the client saw them.
type StackHead struct {
	Index        int64
	HeadCommitID string
}

// ErrStackMerge is the pull request of a stack that could not be merged and why.
type ErrStackMerge struct {
	Index int64
	Err   error
}

func (e ErrStackMerge) Error() string {
	return fmt.Sprintf("pull request #%d: %v", e.Index, e.Err)
}

func (e ErrStackMerge) Unwrap() error {
	return e.Err
}

// StackRequiresMergeQueue returns whether the base branch of the stack requires the merge queue, which Merge stack
// can't use: it merges each pull request outside the queue.
func StackRequiresMergeQueue(ctx context.Context, baseRepoID int64, base string) (bool, error) {
	rules, err := git_model.GetMatchedProtectedBranchRules(ctx, baseRepoID, base)
	if err != nil {
		return false, err
	}
	return git_model.MergeQueueRule(rules) != nil, nil
}

// MergeStack merges the pull requests of the stack from the bottom up to pr into the base branch of the stack, each
// one retargeted to it first. expected lists them as the client saw them, from the bottom; the call is refused with
// ErrStackChanged unless it is the current chain. Every pull request must pass the merge checks as if it targeted the
// base branch, and still have the head the client saw, before anything is merged. It stops at the first failure with
// ErrStackMerge and returns the indexes of the pull requests it merged, which stay merged. The pull requests based on
// the merged ones are retargeted to the base branch. Branches are not deleted. It is refused with ErrStackMergeQueue
// when the base branch requires the merge queue.
func MergeStack(ctx context.Context, doer *user_model.User, perm *access_model.Permission, pr *issues_model.PullRequest, style repo_model.MergeStyle, expected []StackHead) ([]int64, error) {
	chain, err := stackChain(ctx, pr, expected)
	if err != nil {
		return nil, err
	}

	base := chain[0].BaseBranch
	if err := chain[0].LoadBaseRepo(ctx); err != nil {
		return nil, err
	}
	if queued, err := StackRequiresMergeQueue(ctx, chain[0].BaseRepoID, base); err != nil {
		return nil, err
	} else if queued {
		return nil, ErrStackMergeQueue
	}
	if err := CheckStackPulls(ctx, doer, perm, chain, expected, style); err != nil {
		return nil, err
	}

	merged := make([]int64, 0, len(chain))
	var mergeErr error
	for i, p := range chain {
		var parent *issues_model.PullRequest // merged by the previous round
		if i > 0 {
			parent = chain[i-1]
		}
		if err := mergeStackPull(ctx, doer, perm, p, parent, expected[i].HeadCommitID, base, style); err != nil {
			if models.IsErrPullRequestHasMerged(err) {
				err = ErrHasMerged
			}
			mergeErr = ErrStackMerge{Index: p.Index, Err: err}
			break
		}
		merged = append(merged, p.Index)
	}
	if len(merged) > 0 {
		// whatever happened, nothing is left based on a branch that is merged now
		retargetStackChildren(ctx, doer, chain[:len(merged)], base)
	}
	return merged, mergeErr
}

// CheckStackPulls checks, without changing anything, that each pull request of chain, a stack from the bottom up
// with the heads of expected, can be merged with style into the base branch of the stack after the ones below it. The
// first failure is ErrStackMerge.
func CheckStackPulls(ctx context.Context, doer *user_model.User, perm *access_model.Permission, chain []*issues_model.PullRequest, expected []StackHead, style repo_model.MergeStyle) error {
	if err := chain[0].LoadBaseRepo(ctx); err != nil {
		return err
	}
	gitRepo, err := gitrepo.OpenRepository(ctx, chain[0].BaseRepo)
	if err != nil {
		return err
	}
	defer gitRepo.Close()
	if len(chain) > 1 {
		if rws, err := actions_model.MatchRequiredWorkflows(ctx, chain[0].BaseRepo, chain[0].BaseBranch); err != nil {
			return err
		} else if len(rws) > 0 {
			return ErrStackRequiredWorkflows
		}
	}
	for i, p := range chain {
		if err := checkStackPull(ctx, doer, perm, gitRepo, chain, p, expected[i].HeadCommitID, chain[0].BaseBranch, style); err != nil {
			return ErrStackMerge{Index: p.Index, Err: err}
		}
	}
	return nil
}

// StackChain returns the pull requests of the stack of pr from the bottom up to pr, refused with ErrStackChanged unless
// they are the ones of expected, or with ErrStackTooLong.
func StackChain(ctx context.Context, pr *issues_model.PullRequest, expected []StackHead) ([]*issues_model.PullRequest, error) {
	return stackChain(ctx, pr, expected)
}

func stackChain(ctx context.Context, pr *issues_model.PullRequest, expected []StackHead) ([]*issues_model.PullRequest, error) {
	chain := []*issues_model.PullRequest{pr}
	stack, err := GetStack(ctx, pr)
	if err != nil {
		return nil, err
	}
	for i, e := range stack.Entries {
		if e.PR.ID == pr.ID {
			chain = make([]*issues_model.PullRequest, i+1)
			for j := range chain {
				chain[j] = stack.Entries[j].PR
			}
			break
		}
	}
	if len(chain) > MaxMergeStackSize {
		return nil, ErrStackTooLong
	}
	if len(chain) != len(expected) {
		return nil, ErrStackChanged
	}
	for i, p := range chain {
		if p.Index != expected[i].Index || expected[i].HeadCommitID == "" {
			return nil, ErrStackChanged
		}
	}
	return chain, nil
}

// checkStackPull checks that the pull request p of chain can be merged into base after its predecessors, without
// changing anything: its head is the one the client saw, it can be retargeted, and the merge checks pass as if it
// targeted base.
func checkStackPull(ctx context.Context, doer *user_model.User, perm *access_model.Permission, gitRepo *git.Repository, chain []*issues_model.PullRequest, p *issues_model.PullRequest, headCommitID, base string, style repo_model.MergeStyle) error {
	if sha, err := gitRepo.GetRefCommitID(p.GetGitRefName()); err != nil {
		return err
	} else if sha != headCommitID {
		return models.ErrSHADoesNotMatch{GivenSHA: headCommitID, CurrentSHA: sha}
	}

	if p.BaseBranch != base {
		if err := p.LoadBaseRepo(ctx); err != nil {
			return err
		}
		if slices.ContainsFunc(chain, func(q *issues_model.PullRequest) bool { return q.HeadBranch == base }) {
			return ErrStackBaseIsHead
		}
		existing, err := issues_model.GetUnmergedPullRequest(ctx, p.HeadRepoID, p.BaseRepoID, p.HeadBranch, base, issues_model.PullRequestFlowGithub)
		if err == nil {
			return issues_model.ErrPullRequestAlreadyExists{
				ID:         existing.ID,
				IssueID:    existing.Index,
				HeadRepoID: existing.HeadRepoID,
				BaseRepoID: existing.BaseRepoID,
				HeadBranch: existing.HeadBranch,
				BaseBranch: existing.BaseBranch,
			}
		} else if !issues_model.IsErrPullRequestNotExist(err) {
			return err
		}
		if err := issue_service.CheckPRTitleRule(ctx, p.BaseRepo, base, p.Issue.Title, false); err != nil {
			return err
		}
	}

	p, err := testChecking(ctx, p)
	if err != nil {
		return err
	}
	return asIfTargeting(ctx, p, base, func(ctx context.Context, check *issues_model.PullRequest) error {
		return CheckPullMergeable(ctx, doer, perm, check, MergeCheckTypeGeneral, false, style)
	})
}

// StackTarget returns a copy of pr that targets base, for the checks of a pull request of a stack that will be
// retargeted to base once the one below it merges. Nothing is written through it.
func StackTarget(pr *issues_model.PullRequest, base string) *issues_model.PullRequest {
	check := *pr
	check.BaseBranch = base
	if pr.Issue != nil {
		issue := *pr.Issue
		issue.PullRequest = &check
		check.Issue = &issue
	}
	return &check
}

// asIfTargeting runs check on a copy of pr that targets base, with the reviews as they will count there once
// changeTargetBranch moved it, in a transaction that is rolled back.
func asIfTargeting(ctx context.Context, pr *issues_model.PullRequest, base string, check func(context.Context, *issues_model.PullRequest) error) error {
	if err := pr.LoadIssue(ctx); err != nil {
		return err
	}
	target := StackTarget(pr, base)
	var checkErr error
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if pr.BaseBranch != base {
			if err := issues_model.DowngradeOfficialReviews(ctx, target); err != nil {
				return err
			}
			// as changeTargetBranch will: the approvals that are stale now are dismissed if the rules of base say so (in
			// code owners mode the check dismisses all of them, so it never passes a merge the retarget would refuse)
			if dismiss, _, err := baseDismissMode(ctx, target); err != nil {
				return err
			} else if dismiss {
				if err := issues_model.DismissStaleApprovals(ctx, target.IssueID); err != nil {
					return err
				}
			}
		}
		checkErr = check(ctx, target)
		return errRollback
	}); !errors.Is(err, errRollback) {
		return err
	}
	return checkErr
}

// CheckStackedPullBranchProtections is CheckPullBranchProtections for pr, a pull request of a stack that still
// targets the head branch of the one below it and will be retargeted to base once that one merges: the rules of base,
// with the reviews as they will count there.
func CheckStackedPullBranchProtections(ctx context.Context, pr *issues_model.PullRequest, base string, exempt func(*git_model.ProtectedBranch) bool) error {
	return asIfTargeting(ctx, pr, base, func(ctx context.Context, check *issues_model.PullRequest) error {
		_, err := CheckPullBranchProtections(ctx, check, false, exempt)
		return err
	})
}

// testChecking runs the conflict check of pr if it is still queued and returns the pull request as it is then, or
// ErrIsChecking if the check could not finish.
func testChecking(ctx context.Context, pr *issues_model.PullRequest) (*issues_model.PullRequest, error) {
	if !pr.IsChecking() {
		return pr, nil
	}
	// a push to the base branch may have queued a check of the pull request: run it now
	_, _, _ = testPRProtected(ctx, pr.ID) // if it can't be locked, the PR is still checking: ErrIsChecking below
	fresh, err := issues_model.GetPullRequestByID(ctx, pr.ID)
	if err != nil {
		return nil, err
	}
	if fresh.IsChecking() {
		return nil, ErrIsChecking
	}
	fresh.Issue = pr.Issue
	return fresh, nil
}

// notifyRetarget notifies that the base branch of pr was changed from oldBase.
func notifyRetarget(ctx context.Context, doer *user_model.User, pr *issues_model.PullRequest, oldBase string) {
	if err := pr.LoadIssue(ctx); err != nil {
		log.Error("%-v LoadIssue: %v", pr, err)
		return
	}
	if err := pr.Issue.LoadRepo(ctx); err != nil {
		log.Error("%-v LoadRepo: %v", pr, err)
		return
	}
	if err := pr.Issue.LoadPoster(ctx); err != nil {
		log.Error("%-v LoadPoster: %v", pr, err)
		return
	}
	notify_service.PullRequestChangeTargetBranch(ctx, doer, pr, oldBase)
}

// retargetStackChildren retargets the open pull requests based on the head branch of one of the merged pull requests
// to base, whatever the setting for children on merge says.
func retargetStackChildren(ctx context.Context, doer *user_model.User, merged []*issues_model.PullRequest, base string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(setting.Git.Timeout.Default)*time.Second)
	defer cancel()

	for _, m := range merged {
		children, err := issues_model.GetUnmergedPullRequestsByBaseInfo(ctx, m.BaseRepoID, m.HeadBranch)
		if err != nil {
			log.Error("GetUnmergedPullRequestsByBaseInfo: %v", err)
			continue
		}
		if err := retargetBranchPulls(ctx, doer, m.BaseRepoID, m.HeadBranch, base, m); err != nil {
			log.Error("RetargetBranchPulls: %v", err)
		}
		for _, c := range children {
			if c, err := issues_model.GetPullRequestByID(ctx, c.ID); err != nil {
				log.Error("GetPullRequestByID: %v", err)
			} else if c.BaseBranch == base {
				notifyRetarget(ctx, doer, c, m.HeadBranch)
			}
		}
	}
}

// mergeStackPull retargets the pull request p of a stack to base, unless it already targets it, and merges it. parent
// is the pull request merged before it, nil for the first.
func mergeStackPull(ctx context.Context, doer *user_model.User, perm *access_model.Permission, p, parent *issues_model.PullRequest, headCommitID, base string, style repo_model.MergeStyle) error {
	// like the web merge, finish the work even if the request is cancelled
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(setting.Git.Timeout.Default)*time.Second)
	defer cancel()

	pr, err := RetargetStackPull(ctx, doer, p, parent, base)
	if err != nil {
		return err
	}
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return err
	}
	gitRepo, err := gitrepo.OpenRepository(ctx, pr.BaseRepo)
	if err != nil {
		return err
	}
	defer gitRepo.Close()
	if err := restackStackPull(ctx, doer, gitRepo, pr, parent, headCommitID); err != nil {
		return err
	}
	if err := CheckPullMergeable(ctx, doer, perm, pr, MergeCheckTypeGeneral, false, style); err != nil {
		return err
	}
	message, _, err := GetDefaultMergeMessage(ctx, gitRepo, pr, style)
	if err != nil {
		return err
	}
	return Merge(ctx, pr, doer, gitRepo, style, headCommitID, message, false)
}

// RetargetStackPull retargets the pull request p of a stack to base, unless it already targets it, and runs its
// conflict check. parent is the pull request below it that merged, nil if none did. It returns the pull request as it
// is then, ErrStackChanged if it was retargeted elsewhere meanwhile.
func RetargetStackPull(ctx context.Context, doer *user_model.User, p, parent *issues_model.PullRequest, base string) (*issues_model.PullRequest, error) {
	pr, err := issues_model.GetPullRequestByID(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	if pr.HasMerged {
		return nil, ErrHasMerged
	}
	if err := pr.LoadIssue(ctx); err != nil {
		return nil, err
	}
	if err := pr.Issue.LoadRepo(ctx); err != nil {
		return nil, err
	}
	if pr.BaseBranch != base {
		if pr.BaseBranch != p.BaseBranch { // retargeted elsewhere meanwhile
			return nil, ErrStackChanged
		}
		oldBase := pr.BaseBranch
		if err := changeTargetBranch(ctx, pr, doer, base, true, parent); err != nil {
			return nil, err
		}
		notifyRetarget(ctx, doer, pr, oldBase)
	}
	return testChecking(ctx, pr)
}

// restackStackPull restacks pr when it conflicts with its base branch only because it still carries the commits of
// parent, merged before it by squash or rebase: its own commits are rebased onto the base branch and Merge stack
// stops with ErrStackRestacked, since the checks and the staleness of the reviews of the new head follow from the
// push. Nothing happens when pr doesn't conflict or carries no rewritten commit of parent, or when the doer may not
// rewrite its head branch: then the merge checks refuse the conflict as before. A conflict of its own commits is
// ErrRestackConflict.
func restackStackPull(ctx context.Context, doer *user_model.User, gitRepo *git.Repository, pr, parent *issues_model.PullRequest, headCommitID string) error {
	if parent == nil || pr.Status != issues_model.PullRequestStatusConflict {
		return nil
	}
	parentHead, err := gitRepo.GetRefCommitID(parent.GetGitRefName())
	if err != nil {
		return err
	}
	if !isAncestor(ctx, gitRepo.Path, parentHead, headCommitID) || isAncestor(ctx, gitRepo.Path, parentHead, git.BranchPrefix+pr.BaseBranch) {
		return nil
	}
	if _, err := Restack(ctx, doer, pr, headCommitID, parentHead); err != nil {
		if errors.Is(err, ErrRestackRefused) || git.IsErrPushRejected(err) {
			log.Info("Merge stack: %-v not restacked: %v", pr, err)
			return nil
		}
		return err
	}
	return ErrStackRestacked
}
