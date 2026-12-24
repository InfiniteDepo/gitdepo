// Copyright 2019 The Gitea Authors.
// All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"forgejo.org/models"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	access_model "forgejo.org/models/perm/access"
	pull_model "forgejo.org/models/pull"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/log"
	"forgejo.org/modules/process"
	"forgejo.org/modules/queue"
	asymkey_service "forgejo.org/services/asymkey"
	issue_service "forgejo.org/services/issue"
	shared_automerge "forgejo.org/services/shared/automerge"

	"xorm.io/builder"
)

// prPatchCheckerQueue represents a queue to handle update pull request tests
var prPatchCheckerQueue *queue.WorkerPoolQueue[string]

var (
	ErrIsClosed              = errors.New("pull is closed")
	ErrUserNotAllowedToMerge = models.ErrDisallowedToMerge{}
	ErrHasMerged             = errors.New("has already been merged")
	ErrIsWorkInProgress      = errors.New("work in progress PRs cannot be merged")
	ErrIsChecking            = errors.New("cannot merge while conflict checking is in progress")
	ErrNotMergeableState     = errors.New("not in mergeable state")
	ErrDependenciesLeft      = errors.New("is blocked by an open dependency")
	ErrHeadBranchMissing     = errors.New("head branch does not exist, can not merge")
)

// AddToTaskQueue adds itself to pull request test task queue.
func AddToTaskQueue(ctx context.Context, pr *issues_model.PullRequest) {
	pr.Status = issues_model.PullRequestStatusChecking
	err := pr.UpdateColsIfNotMerged(ctx, "status")
	if err != nil {
		log.Error("AddToTaskQueue(%-v).UpdateCols.(add to queue): %v", pr, err)
		return
	}
	log.Trace("Adding %-v to the test pull requests queue", pr)
	err = prPatchCheckerQueue.Push(strconv.FormatInt(pr.ID, 10))
	if err != nil && err != queue.ErrAlreadyInQueue {
		log.Error("Error adding %-v to the test pull requests queue: %v", pr, err)
	}
}

type MergeCheckType int

const (
	MergeCheckTypeGeneral  MergeCheckType = iota // general merge checks for "merge", "rebase", "squash", etc
	MergeCheckTypeManually                       // Manually Merged button (mark a PR as merged manually)
	MergeCheckTypeAuto                           // Auto Merge (Scheduled Merge) After Checks Succeed
)

// CheckPullMergeable check if the pull mergeable based on all conditions (branch protection, merge options, ...)
func CheckPullMergeable(stdCtx context.Context, doer *user_model.User, perm *access_model.Permission, pr *issues_model.PullRequest, mergeCheckType MergeCheckType, adminSkipProtectionCheck bool, mergeStyle repo_model.MergeStyle) error {
	var first error
	if err := mergeChecks(stdCtx, doer, perm, pr, mergeCheckType, adminSkipProtectionCheck, mergeStyle, func(veto error) bool {
		first = veto
		return false
	}); err != nil {
		return err
	}
	return first
}

// mergeChecks runs every check of a merge in order and passes each one that blocks it to veto, which returns whether
// to go on. It returns only errors that are no veto.
func mergeChecks(stdCtx context.Context, doer *user_model.User, perm *access_model.Permission, pr *issues_model.PullRequest, mergeCheckType MergeCheckType, adminSkipProtectionCheck bool, mergeStyle repo_model.MergeStyle, veto func(error) bool) error {
	return db.WithTx(stdCtx, func(ctx context.Context) error {
		if pr.HasMerged {
			veto(ErrHasMerged)
			return nil
		}

		if err := pr.LoadIssue(ctx); err != nil {
			log.Error("Unable to load issue[%d] for %-v: %v", pr.IssueID, pr, err)
			return err
		} else if pr.Issue.IsClosed {
			veto(ErrIsClosed)
			return nil
		}

		// a queued pull request merges only through the queue, which checks its target on its own: a stacked one
		// targets the branch below it, whose rules don't require the queue
		if e, err := pull_model.GetMergeQueueEntryByPullID(ctx, pr.ID); err != nil {
			return err
		} else if e != nil && !veto(ErrInMergeQueue(e.BaseBranch)) {
			return nil
		}

		if allowedMerge, err := IsUserAllowedToMerge(ctx, pr, *perm, doer); err != nil {
			log.Error("Error whilst checking if %-v is allowed to merge %-v: %v", doer, pr, err)
			return err
		} else if !allowedMerge && !veto(ErrUserNotAllowedToMerge) {
			return nil
		}

		if mergeCheckType == MergeCheckTypeManually {
			// if doer is doing "manually merge" (mark as merged manually), do not check anything
			return nil
		}

		if pr.IsWorkInProgress(ctx) && !veto(ErrIsWorkInProgress) {
			return nil
		}

		if err := pr.LoadBaseRepo(ctx); err != nil {
			return err
		}
		if err := issue_service.CheckPRTitleRule(ctx, pr.BaseRepo, pr.BaseBranch, pr.Issue.Title, true); err != nil {
			if !git_model.IsErrPRTitleRule(err) {
				return err
			}
			if !veto(err) {
				return nil
			}
		}

		// not an exemption of IsAdminExempt: styles are no protection check, a force merge needs an allowed one too
		rules, err := git_model.GetMatchedProtectedBranchRules(ctx, pr.BaseRepoID, pr.BaseBranch)
		if err != nil {
			return err
		}
		if err := CheckMergeStyleWithRules(ctx, pr, rules, mergeStyle); err != nil {
			if !models.IsErrInvalidMergeStyle(err) {
				return err
			}
			if !veto(err) {
				return nil
			}
		}

		if !pr.CanAutoMerge() && !pr.IsEmpty() {
			if !veto(ErrNotMergeableState) {
				return nil
			}
		} else if pr.IsChecking() && !veto(ErrIsChecking) {
			return nil
		}

		// if the doer is admin, they could skip the check of a rule that doesn't apply to admins
		var exempt func(*git_model.ProtectedBranch) bool
		if adminSkipProtectionCheck {
			isRepoAdmin, err := access_model.IsUserRepoAdmin(ctx, pr.BaseRepo, doer)
			if err != nil {
				log.Error("Unable to check if %-v is a repo admin in %-v: %v", doer, pr.BaseRepo, err)
				return err
			}
			exempt = func(pb *git_model.ProtectedBranch) bool {
				if doer.IsAdmin {
					return true // instance admin can skip the check
				}
				ok, err := pb.IsAdminExempt(ctx, doer, isRepoAdmin)
				if err != nil {
					log.Error("IsAdminExempt: %v", err)
				}
				return ok
			}
		}

		goOn := true
		if err := pullBranchProtectionChecks(ctx, pr, false, exempt, func(_ *git_model.ProtectedBranch, err error) bool {
			// when doing Auto Merge (Scheduled Merge After Checks Succeed), skip the branch protection check, but not a
			// missing head branch, which no check can fix
			var disallowed models.ErrDisallowedToMerge
			if mergeCheckType == MergeCheckTypeAuto && !(errors.As(err, &disallowed) && disallowed.Check == VetoHeadBranchMissing) {
				return true
			}
			goOn = veto(err)
			return goOn
		}); err != nil {
			log.Error("Error whilst checking pull branch protection for %-v: %v", pr, err)
			return err
		}
		if !goOn {
			return nil
		}

		if _, err := isSignedIfRequired(ctx, pr, rules, doer, mergeStyle); err != nil {
			if !asymkey_service.IsErrWontSign(err) {
				return err
			}
			if !veto(err) {
				return nil
			}
		}

		if noDeps, err := issues_model.IssueNoDependenciesLeft(ctx, pr.Issue); err != nil {
			return err
		} else if !noDeps {
			veto(ErrDependenciesLeft)
		}

		return nil
	})
}

// isSignedIfRequired check if merge will be signed if required
func isSignedIfRequired(ctx context.Context, pr *issues_model.PullRequest, rules git_model.ProtectedBranchRules, doer *user_model.User, mergeStyle repo_model.MergeStyle) (bool, error) {
	if !slices.ContainsFunc(rules, func(pb *git_model.ProtectedBranch) bool { return pb.RequireSignedCommits }) {
		return true, nil
	}

	if !isMergeSigningRequired(mergeStyle) {
		return true, nil
	}

	sign, _, _, err := asymkey_service.SignMerge(ctx, pr, doer, pr.BaseRepo.RepoPath(), pr.BaseBranch, pr.GetGitRefName())

	return sign, err
}

func isMergeSigningRequired(mergeStyle repo_model.MergeStyle) bool {
	// Only fast-forward-only is guaranteed not to create a new commit. Rebase
	// rewrites commits when the pull request is behind, and it can also amend
	// the tip commit when a REBASE_TEMPLATE is configured.
	return mergeStyle != repo_model.MergeStyleFastForwardOnly
}

// checkAndUpdateStatus checks if pull request is possible to leaving checking status,
// and set to be either conflict or mergeable.
func checkAndUpdateStatus(ctx context.Context, pr *issues_model.PullRequest) bool {
	// If status has not been changed to conflict by testPatch then we are mergeable
	if pr.Status == issues_model.PullRequestStatusChecking {
		pr.Status = issues_model.PullRequestStatusMergeable
	}

	// Make sure there is no waiting test to process before leaving the checking status.
	has, err := prPatchCheckerQueue.Has(strconv.FormatInt(pr.ID, 10))
	if err != nil {
		log.Error("Unable to check if the queue is waiting to reprocess %-v. Error: %v", pr, err)
	}

	if has {
		log.Trace("Not updating status for %-v as it is due to be rechecked", pr)
		return false
	}

	if err := pr.UpdateColsIfNotMerged(ctx, "merge_base", "status", "conflicted_files", "changed_protected_files"); err != nil {
		log.Error("Update[%-v]: %v", pr, err)
		return false
	}

	return true
}

// getMergeCommit checks if a pull request has been merged
// Returns the git.Commit of the pull request if merged
func getMergeCommit(ctx context.Context, pr *issues_model.PullRequest) (*git.Commit, error) {
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return nil, fmt.Errorf("unable to load base repo for %s: %w", pr, err)
	}

	prHeadRef := pr.GetGitRefName()

	// Check if the pull request is merged into BaseBranch
	if _, _, err := git.NewCommand(ctx, "merge-base", "--is-ancestor").
		AddDynamicArguments(prHeadRef, pr.BaseBranch).
		RunStdString(&git.RunOpts{Dir: pr.BaseRepo.RepoPath()}); err != nil {
		if strings.Contains(err.Error(), "exit status 1") {
			// prHeadRef is not an ancestor of the base branch
			return nil, nil
		}
		// Errors are signaled by a non-zero status that is not 1
		return nil, fmt.Errorf("%-v git merge-base --is-ancestor: %w", pr, err)
	}

	// If merge-base successfully exits then prHeadRef is an ancestor of pr.BaseBranch

	// Find the head commit id
	prHeadCommitID, err := git.GetFullCommitID(ctx, pr.BaseRepo.RepoPath(), prHeadRef)
	if err != nil {
		return nil, fmt.Errorf("GetFullCommitID(%s) in %s: %w", prHeadRef, pr.BaseRepo.FullName(), err)
	}

	gitRepo, err := gitrepo.OpenRepository(ctx, pr.BaseRepo)
	if err != nil {
		return nil, fmt.Errorf("%-v OpenRepository: %w", pr.BaseRepo, err)
	}
	defer gitRepo.Close()

	objectFormat := git.ObjectFormatFromName(pr.BaseRepo.ObjectFormatName)

	// Get the commit from BaseBranch where the pull request got merged
	mergeCommit, _, err := git.NewCommand(ctx, "rev-list", "--ancestry-path", "--merges", "--reverse").
		AddDynamicArguments(prHeadCommitID + ".." + pr.BaseBranch).
		RunStdString(&git.RunOpts{Dir: pr.BaseRepo.RepoPath()})
	if err != nil {
		return nil, fmt.Errorf("git rev-list --ancestry-path --merges --reverse: %w", err)
	} else if len(mergeCommit) < objectFormat.FullLength() {
		// PR was maybe fast-forwarded, so just use last commit of PR
		mergeCommit = prHeadCommitID
	}
	mergeCommit = strings.TrimSpace(mergeCommit)

	commit, err := gitRepo.GetCommit(mergeCommit)
	if err != nil {
		return nil, fmt.Errorf("GetMergeCommit[%s]: %w", mergeCommit, err)
	}

	return commit, nil
}

// InitializePullRequests checks and tests untested patches of pull requests.
func InitializePullRequests(ctx context.Context) {
	prs, err := issues_model.GetPullRequestIDsByCheckStatus(ctx, issues_model.PullRequestStatusChecking)
	if err != nil {
		log.Error("Find Checking PRs: %v", err)
		return
	}
	for _, prID := range prs {
		select {
		case <-ctx.Done():
			return
		default:
			log.Trace("Adding PR[%d] to the pull requests patch checking queue", prID)
			if err := prPatchCheckerQueue.Push(strconv.FormatInt(prID, 10)); err != nil {
				log.Error("Error adding PR[%d] to the pull requests patch checking queue %v", prID, err)
			}
		}
	}
}

// handle passed PR IDs and test the PRs. A PR whose lock could not be taken is returned, so the queue pushes it
// again: dropping it would leave the PR "checking" until the next push.
func handler(items ...string) (unhandled []string) {
	for _, s := range items {
		id, _ := strconv.ParseInt(s, 10, 64)
		if !testPR(id) {
			unhandled = append(unhandled, s)
		}
	}
	return unhandled
}

// testPR tests the PR, and is false if it could not lock it.
func testPR(id int64) bool {
	ctx, _, finished := process.GetManager().AddContext(graceful.GetManager().HammerContext(), fmt.Sprintf("Test PR[%d] from patch checking queue", id))
	defer finished()

	pr, updated, err := testPRProtected(ctx, id)
	if err != nil {
		return false
	}
	if pr != nil && updated {
		shared_automerge.AddToQueueIfMergeable(ctx, pr)
	}
	return true
}

// testPRProtected tests the PR under its lock. The error is only that of taking the lock: the test was not run.
func testPRProtected(ctx context.Context, id int64) (*issues_model.PullRequest, bool, error) {
	ctx, release, err := lockPull(ctx, id)
	if err != nil {
		log.Error("Unable to lock PR[%d] for testPR, it is queued again: %v", id, err)
		return nil, false, err
	}
	defer release()

	pr, err := issues_model.GetPullRequestByID(ctx, id)
	if err != nil {
		log.Error("Unable to GetPullRequestByID[%d] for testPR: %v", id, err)
		return nil, false, nil
	}

	log.Trace("Testing %-v", pr)
	defer func() {
		log.Trace("Done testing %-v (status: %s)", pr, pr.Status)
	}()

	if pr.HasMerged {
		log.Trace("%-v is already merged (status: %s, merge commit: %s)", pr, pr.Status, pr.MergedCommitID)
		return nil, false, nil
	}

	if manuallyMerged(ctx, pr) {
		log.Trace("%-v is manually merged (status: %s, merge commit: %s)", pr, pr.Status, pr.MergedCommitID)
		return nil, false, nil
	}

	if err := TestPatch(pr); err != nil {
		log.Error("testPatch[%-v]: %v", pr, err)
		pr.Status = issues_model.PullRequestStatusError
		if err := pr.UpdateCols(ctx, "status"); err != nil {
			log.Error("update pr [%-v] status to PullRequestStatusError failed: %v", pr, err)
		}
		return nil, false, nil
	}

	return pr, checkAndUpdateStatus(ctx, pr), nil
}

// CheckPRsForBaseBranch check all pulls with baseBrannch
func CheckPRsForBaseBranch(ctx context.Context, baseRepo *repo_model.Repository, baseBranchName string) error {
	prs, err := issues_model.GetUnmergedPullRequestsByBaseInfo(ctx, baseRepo.ID, baseBranchName)
	if err != nil {
		return err
	}

	for _, pr := range prs {
		AddToTaskQueue(ctx, pr)
	}

	return nil
}

// Init runs the task queue to test all the checking status pull requests
func Init() error {
	if err := LoadMergeMessageTemplates(); err != nil {
		return err
	}

	prPatchCheckerQueue = queue.CreateUniqueQueue(graceful.GetManager().ShutdownContext(), "pr_patch_checker", handler)

	if prPatchCheckerQueue == nil {
		return errors.New("unable to create pr_patch_checker queue")
	}

	go graceful.GetManager().RunWithCancel(prPatchCheckerQueue)
	go graceful.GetManager().RunWithShutdownContext(InitializePullRequests)
	return nil
}

// CheckPRsForOrgRule rechecks the open pull requests whose base branch the organization rule protects,
// so their changed protected files follow the rule.
func CheckPRsForOrgRule(ctx context.Context, rule *git_model.ProtectedBranch) error {
	repoIDs := builder.Select("id").From("repository").Where(builder.Eq{"owner_id": rule.OrgID})
	if rule.GroupID != 0 {
		repoIDs = builder.Select("id").From("repository").Where(builder.Eq{"owner_id": rule.OrgID, "group_id": rule.GroupID})
	}
	if rule.ApplyToSelectedRepos {
		repoIDs = builder.Select("repo_id").From("protected_branch_repo").Where(builder.Eq{"protected_branch_id": rule.ID})
	}
	return checkOpenPRs(ctx, repoIDs, rule.Match)
}

// CheckPRsForRepo rechecks every open pull request of the repository, after it moved to other rules.
func CheckPRsForRepo(ctx context.Context, repoID int64) error {
	return checkOpenPRs(ctx, repoID, func(string) bool { return true })
}

func checkOpenPRs(ctx context.Context, baseRepoIDs any, matchBranch func(string) bool) error {
	var prs []*issues_model.PullRequest
	if err := db.GetEngine(ctx).Join("INNER", "issue", "issue.id = pull_request.issue_id").
		Where(builder.Eq{"pull_request.has_merged": false, "issue.is_closed": false}).
		And(builder.In("pull_request.base_repo_id", baseRepoIDs)).Find(&prs); err != nil {
		return err
	}
	for _, pr := range prs {
		if matchBranch(pr.BaseBranch) {
			AddToTaskQueue(ctx, pr)
		}
	}
	return nil
}
