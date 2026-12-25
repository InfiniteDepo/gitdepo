// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"forgejo.org/models"
	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/perm/access"
	pull_model "forgejo.org/models/pull"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/log"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/queue"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	webhook_module "forgejo.org/modules/webhook"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/services/branchworkflow"
	notify_service "forgejo.org/services/notify"
	pull_service "forgejo.org/services/pull"
	files_service "forgejo.org/services/repository/files"

	"xorm.io/builder"
)

// CreateNewBranch creates a new repository branch
func CreateNewBranch(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, gitRepo *git.Repository, oldBranchName, branchName string) (err error) {
	branch, err := git_model.GetBranch(ctx, repo.ID, oldBranchName)
	if err != nil {
		return err
	}

	return CreateNewBranchFromCommit(ctx, doer, repo, gitRepo, branch.CommitID, branchName)
}

// Branch contains the branch information
type Branch struct {
	DBBranch          *git_model.Branch
	IsProtected       bool
	HasMergeQueue     bool
	CanDelete         bool // the branch isn't protected, or the doer is in the rule's delete allow-list
	IsIncluded        bool
	CommitsAhead      int
	CommitsBehind     int
	LatestPullRequest *issues_model.PullRequest
	MergeMovedOn      bool
}

// LoadBranches loads branches from the repository limited by page & pageSize, and by the condition extra on the branch table if it is set.
func LoadBranches(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, gitRepo *git.Repository, isDeletedBranch optional.Option[bool], keyword string, extra builder.Cond, page, pageSize int) (*Branch, []*Branch, int64, error) {
	defaultDBBranch, err := git_model.GetBranch(ctx, repo.ID, repo.DefaultBranch)
	if err != nil {
		return nil, nil, 0, err
	}

	branchOpts := git_model.FindBranchOptions{
		RepoID:          repo.ID,
		IsDeletedBranch: isDeletedBranch,
		ListOptions: db.ListOptions{
			Page:     page,
			PageSize: pageSize,
		},
		Keyword:            keyword,
		Cond:               extra,
		ExcludeBranchNames: []string{repo.DefaultBranch},
	}

	dbBranches, totalNumOfBranches, err := db.FindAndCount[git_model.Branch](ctx, branchOpts)
	if err != nil {
		return nil, nil, 0, err
	}

	if err := git_model.BranchList(dbBranches).LoadDeletedBy(ctx); err != nil {
		return nil, nil, 0, err
	}
	if err := git_model.BranchList(dbBranches).LoadPusher(ctx); err != nil {
		return nil, nil, 0, err
	}

	rules, err := git_model.FindProtectedBranchRulesForRepo(ctx, repo)
	if err != nil {
		return nil, nil, 0, err
	}

	repoIDToRepo := map[int64]*repo_model.Repository{}
	repoIDToRepo[repo.ID] = repo

	repoIDToGitRepo := map[int64]*git.Repository{}
	repoIDToGitRepo[repo.ID] = gitRepo

	branches := make([]*Branch, 0, len(dbBranches))
	for i := range dbBranches {
		branch, err := loadOneBranch(ctx, doer, repo, dbBranches[i], &rules, repoIDToRepo, repoIDToGitRepo)
		if err != nil {
			log.Error("loadOneBranch() on repo #%d, branch '%s' failed: %v", repo.ID, dbBranches[i].Name, err)

			// TODO: Ideally, we would only do this if the branch doesn't exist
			// anymore. That is not practical to check here currently, so we do
			// this for all kinds of errors.
			totalNumOfBranches--
			continue
		}

		branches = append(branches, branch)
	}

	// Always add the default branch
	log.Debug("loadOneBranch: load default: '%s'", defaultDBBranch.Name)
	defaultBranch, err := loadOneBranch(ctx, doer, repo, defaultDBBranch, &rules, repoIDToRepo, repoIDToGitRepo)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("loadOneBranch: %v", err)
	}

	return defaultBranch, branches, totalNumOfBranches, nil
}

func loadOneBranch(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, dbBranch *git_model.Branch, protectedBranches *git_model.ProtectedBranchRules,
	repoIDToRepo map[int64]*repo_model.Repository,
	repoIDToGitRepo map[int64]*git.Repository,
) (*Branch, error) {
	log.Trace("loadOneBranch: '%s'", dbBranch.Name)

	branchName := dbBranch.Name
	matched := protectedBranches.GetMatched(branchName)
	isProtected := len(matched) > 0
	canDelete := !slices.ContainsFunc(matched, func(p *git_model.ProtectedBranch) bool { return doer == nil || !p.CanUserDelete(ctx, doer) })

	var divergence *git.DivergeObject

	// it's not default branch
	if repo.DefaultBranch != dbBranch.Name && !dbBranch.IsDeleted {
		var err error
		divergence, err = files_service.CountDivergingCommits(ctx, repo, git.BranchPrefix+branchName)
		if err != nil {
			return nil, fmt.Errorf("CountDivergingCommits: %v", err)
		}
	}

	if divergence == nil {
		// tolerate the error that we cannot get divergence
		divergence = &git.DivergeObject{Ahead: -1, Behind: -1}
	}

	pr, err := issues_model.GetLatestPullRequestByHeadInfo(ctx, repo.ID, branchName)
	if err != nil {
		return nil, fmt.Errorf("GetLatestPullRequestByHeadInfo: %v", err)
	}
	headCommit := dbBranch.CommitID

	mergeMovedOn := false
	if pr != nil {
		pr.HeadRepo = repo
		if err := pr.LoadIssue(ctx); err != nil {
			return nil, fmt.Errorf("LoadIssue: %v", err)
		}
		if repo, ok := repoIDToRepo[pr.BaseRepoID]; ok {
			pr.BaseRepo = repo
		} else if err := pr.LoadBaseRepo(ctx); err != nil {
			return nil, fmt.Errorf("LoadBaseRepo: %v", err)
		} else {
			repoIDToRepo[pr.BaseRepoID] = pr.BaseRepo
		}
		pr.Issue.Repo = pr.BaseRepo

		if pr.HasMerged {
			baseGitRepo, ok := repoIDToGitRepo[pr.BaseRepoID]
			if !ok {
				baseGitRepo, err = gitrepo.OpenRepository(ctx, pr.BaseRepo)
				if err != nil {
					return nil, fmt.Errorf("OpenRepository: %v", err)
				}
				defer baseGitRepo.Close()
				repoIDToGitRepo[pr.BaseRepoID] = baseGitRepo
			}
			pullCommit, err := baseGitRepo.GetRefCommitID(pr.GetGitRefName())
			if err != nil && !git.IsErrNotExist(err) {
				return nil, fmt.Errorf("GetBranchCommitID: %v", err)
			}
			if err == nil && headCommit != pullCommit {
				// the head has moved on from the merge - we shouldn't delete
				mergeMovedOn = true
			}
		}
	}

	isIncluded := divergence.Ahead == 0 && repo.DefaultBranch != branchName
	return &Branch{
		DBBranch:          dbBranch,
		IsProtected:       isProtected,
		HasMergeQueue:     git_model.MergeQueueRule(matched) != nil,
		CanDelete:         canDelete,
		IsIncluded:        isIncluded,
		CommitsAhead:      divergence.Ahead,
		CommitsBehind:     divergence.Behind,
		LatestPullRequest: pr,
		MergeMovedOn:      mergeMovedOn,
	}, nil
}

// checkBranchName validates branch name with existing repository branches
func checkBranchName(ctx context.Context, repo *repo_model.Repository, name string) error {
	if git.IsReservedRefName(name) {
		return git_model.ErrBranchNameReserved{BranchName: name}
	}
	_, err := gitrepo.WalkReferences(ctx, repo, func(_, refName string) error {
		branchRefName := strings.TrimPrefix(refName, git.BranchPrefix)
		switch {
		case branchRefName == name:
			return git_model.ErrBranchAlreadyExists{
				BranchName: name,
			}
		// If branchRefName like a/b but we want to create a branch named a then we have a conflict
		case strings.HasPrefix(branchRefName, name+"/"):
			return git_model.ErrBranchNameConflict{
				BranchName: branchRefName,
			}
			// Conversely if branchRefName like a but we want to create a branch named a/b then we also have a conflict
		case strings.HasPrefix(name, branchRefName+"/"):
			return git_model.ErrBranchNameConflict{
				BranchName: branchRefName,
			}
		case refName == git.TagPrefix+name:
			return models.ErrTagAlreadyExists{
				TagName: name,
			}
		}
		return nil
	})

	return err
}

// SyncBranchesToDB sync the branch information in the database.
// It will check whether the branches of the repository have never been synced before.
// If so, it will sync all branches of the repository.
// Otherwise, it will sync the branches that need to be updated.
func SyncBranchesToDB(ctx context.Context, repoID, pusherID int64, branchNames, commitIDs []string, getCommit func(commitID string) (*git.Commit, error)) error {
	// Some designs that make the code look strange but are made for performance optimization purposes:
	// 1. Sync branches in a batch to reduce the number of DB queries.
	// 2. Lazy load commit information since it may be not necessary.
	// 3. Exit early if synced all branches of git repo when there's no branch in DB.
	// 4. Check the branches in DB if they are already synced.
	//
	// If the user pushes many branches at once, the Git hook will call the internal API in batches, rather than all at once.
	// See https://github.com/go-gitea/gitea/blob/cb52b17f92e2d2293f7c003649743464492bca48/cmd/hook.go#L27
	// For the first batch, it will hit optimization 3.
	// For other batches, it will hit optimization 4.

	if len(branchNames) != len(commitIDs) {
		return errors.New("branchNames and commitIDs length not match")
	}

	return db.WithTx(ctx, func(ctx context.Context) error {
		branches, err := git_model.GetBranches(ctx, repoID, branchNames, true)
		if err != nil {
			return fmt.Errorf("git_model.GetBranches: %v", err)
		}

		if len(branches) == 0 {
			// if user haven't visit UI but directly push to a branch after upgrading from 1.20 -> 1.21,
			// we cannot simply insert the branch but need to check we have branches or not
			hasBranch, err := db.Exist[git_model.Branch](ctx, git_model.FindBranchOptions{
				RepoID:          repoID,
				IsDeletedBranch: optional.Some(false),
			}.ToConds())
			if err != nil {
				return err
			}
			if !hasBranch {
				if _, err = repo_module.SyncRepoBranches(ctx, repoID, pusherID); err != nil {
					return fmt.Errorf("repo_module.SyncRepoBranches %d failed: %v", repoID, err)
				}
				return nil
			}
		}

		branchMap := make(map[string]*git_model.Branch, len(branches))
		for _, branch := range branches {
			branchMap[branch.Name] = branch
		}

		newBranches := make([]*git_model.Branch, 0, len(branchNames))

		for i, branchName := range branchNames {
			commitID := commitIDs[i]
			branch, exist := branchMap[branchName]
			if exist && branch.CommitID == commitID && !branch.IsDeleted {
				continue
			}

			commit, err := getCommit(commitID)
			if err != nil {
				return fmt.Errorf("get commit of %s failed: %v", branchName, err)
			}

			if exist {
				if _, err := git_model.UpdateBranch(ctx, repoID, pusherID, branchName, commit); err != nil {
					return fmt.Errorf("git_model.UpdateBranch %d:%s failed: %v", repoID, branchName, err)
				}
				continue
			}

			// if database have branches but not this branch, it means this is a new branch
			newBranches = append(newBranches, &git_model.Branch{
				RepoID:        repoID,
				Name:          branchName,
				CommitID:      commit.ID.String(),
				CommitMessage: commit.Summary(),
				PusherID:      pusherID,
				CommitTime:    timeutil.TimeStamp(commit.Committer.When.Unix()),
			})
		}

		if len(newBranches) > 0 {
			return db.Insert(ctx, newBranches)
		}
		return nil
	})
}

// CreateNewBranchFromCommit creates a new repository branch
func CreateNewBranchFromCommit(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, gitRepo *git.Repository, commitID, branchName string) (err error) {
	ctx, unlock, err := repo_module.LockWrite(ctx, repo)
	if err != nil {
		return err
	}
	defer unlock()
	err = repo.MustNotBeArchived()
	if err != nil {
		return err
	}

	// Check if branch name can be used
	if err := checkBranchName(ctx, repo, branchName); err != nil {
		return err
	}

	// the pre-receive hook checks (and records an exemption) again; this gives the caller the error, not a rejected push
	if _, err := branchworkflow.CheckNewBranch(ctx, repo, doer.ID, false, branchName); err != nil {
		return err
	}

	if err := git.Push(ctx, repo.RepoPath(), git.PushOptions{
		Remote: repo.RepoPath(),
		Branch: fmt.Sprintf("%s:%s%s", commitID, git.BranchPrefix, branchName),
		Env:    repo_module.PushingEnvironment(ctx, doer, repo),
	}); err != nil {
		if git.IsErrPushOutOfDate(err) || git.IsErrPushRejected(err) {
			return err
		}
		return fmt.Errorf("push: %w", err)
	}
	return nil
}

// RenameBranch rename a branch
func RenameBranch(ctx context.Context, repo *repo_model.Repository, doer *user_model.User, gitRepo *git.Repository, from, to string) (string, error) {
	ctx, gitRepo, unlock, err := repo_module.LockWriteGitRepo(ctx, repo, gitRepo)
	if err != nil {
		return "", err
	}
	defer unlock()
	err = repo.MustNotBeArchived()
	if err != nil {
		return "", err
	}

	if from == to {
		return "target_exist", nil
	}

	if git.IsReservedRefName(to) {
		return "", git_model.ErrBranchNameReserved{BranchName: to}
	}

	// the merge queue's builds are its own
	if gitRepo.IsBranchExist(to) || pull_model.IsMergeQueueBranch(to) {
		return "target_exist", nil
	}

	if !gitRepo.IsBranchExist(from) || pull_model.IsMergeQueueBranch(from) {
		return "from_not_exist", nil
	}

	// the default branch is exempt from the push rule's branch name, as on push
	if from != repo.DefaultBranch {
		rule, err := git_model.GetPushRule(ctx, repo.ID)
		if err == nil && rule != nil {
			err = rule.Compile()
		}
		if err != nil {
			return "", err
		}
		if rule != nil && rule.BranchNameRe != nil && !rule.BranchNameRe.MatchString(to) {
			return "push_rule", nil
		}
	}

	// a rename makes a new name, which the model's required branch type applies to (the default branch is exempt, as above)
	exempt := false
	if from != repo.DefaultBranch {
		var err error
		if exempt, err = branchworkflow.CheckNewBranch(ctx, repo, doer.ID, false, to); err != nil {
			return "", err
		}
	}

	renamedDefault := false
	if err := git_model.RenameBranch(ctx, repo, from, to, func(ctx context.Context, isDefault bool) error {
		renamedDefault = isDefault
		// recorded in the rename's transaction: a rename that fails leaves no entry
		if exempt {
			if err := branchworkflow.RecordNamingExempt(ctx, repo, to, "rename"); err != nil {
				return err
			}
		}
		err2 := gitRepo.RenameBranch(from, to)
		if err2 != nil {
			return err2
		}

		if isDefault {
			// if default branch changed, we need to delete all schedules and cron jobs
			if err := actions_model.DeleteScheduleTaskByRepo(ctx, repo.ID); err != nil {
				log.Error("DeleteCronTaskByRepo: %v", err)
			}
			// cancel running cron jobs of this repository and delete old schedules
			if err := actions_service.CancelPreviousJobs(
				ctx,
				repo.ID,
				from,
				"",
				webhook_module.HookEventSchedule,
			); err != nil {
				log.Error("CancelPreviousJobs: %v", err)
			}

			err2 = gitrepo.SetDefaultBranch(ctx, repo, to)
			if err2 != nil {
				return err2
			}
		}

		return nil
	}); err != nil {
		return "", err
	}
	refNameTo := git.RefNameFromBranch(to)
	refID, err := gitRepo.GetRefCommitID(refNameTo.String())
	if err != nil {
		return "", err
	}

	notify_service.DeleteRef(ctx, doer, repo, git.RefNameFromBranch(from))
	notify_service.CreateRef(ctx, doer, repo, refNameTo, refID)
	if renamedDefault {
		notify_service.ChangeDefaultBranch(ctx, repo)
	}

	return "", nil
}

// enmuerates all branch related errors
var (
	ErrBranchIsDefault     = errors.New("branch is default")
	ErrBranchInUse         = errors.New("branch is used by another open pull request")
	ErrBranchHasNewCommits = errors.New("branch has new commits")
)

// The kept reasons that don't come from branchworkflow.KeptReason.
const (
	KeptNewCommits = "new_commits"
	KeptPermission = "permission"
)

// ErrBranchKept says that a branch is kept because of the branching model or a protection rule; Reason is one of
// the branchworkflow.Kept constants.
type ErrBranchKept struct {
	Reason string
}

func (e ErrBranchKept) Error() string {
	return "branch is kept: " + e.Reason
}

// DeleteBranchTestHook, when set by a test, runs in DeleteBranch after the checks and before the deletion, where a push
// from another request can land.
var DeleteBranchTestHook func(repo *repo_model.Repository, branchName string)

var errBranchSwap = errors.New("the branch could not be deleted at the expected commit")

// CheckDeleteBranch runs DeleteBranch's checks without deleting anything: it returns the commit the branch is at and
// whether the branch has no live database record, or the error DeleteBranch would return.
func CheckDeleteBranch(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, gitRepo *git.Repository, branchName, expected string) (string, bool, error) {
	if err := repo.MustNotBeArchived(); err != nil {
		return "", false, err
	}

	if branchName == repo.DefaultBranch {
		return "", false, ErrBranchIsDefault
	}
	if pull_model.IsMergeQueueBranch(branchName) {
		return "", false, git_model.ErrBranchIsProtected
	}

	rules, err := git_model.GetMatchedProtectedBranchRules(ctx, repo.ID, branchName)
	if err != nil {
		return "", false, err
	}
	for _, protectBranch := range rules {
		if !protectBranch.CanUserDelete(ctx, doer) {
			return "", false, git_model.ErrBranchIsProtected
		}
	}

	rawBranch, err := git_model.GetBranch(ctx, repo.ID, branchName)
	if err != nil && !git_model.IsErrBranchNotExist(err) {
		return "", false, fmt.Errorf("GetBranch: %v", err)
	}

	// database branch record not exist or it's a deleted branch
	notExist := git_model.IsErrBranchNotExist(err) || rawBranch.IsDeleted

	tip, err := gitRepo.GetBranchCommitID(branchName)
	if git.IsErrNotExist(err) {
		return "", false, git.ErrBranchNotExist{Name: branchName}
	} else if err != nil {
		return "", false, err
	}
	if expected == "" {
		expected = tip
	}
	if tip != expected {
		return "", false, ErrBranchHasNewCommits
	}
	return expected, notExist, nil
}

// DeleteBranch deletes a branch only while it is at expected, the commit the caller checked (a merge, a merged-branch
// scan, the page the doer saw); an empty expected means the tip as it is now. A branch that moved is refused with
// ErrBranchHasNewCommits and nothing is recorded or deleted.
func DeleteBranch(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, gitRepo *git.Repository, branchName, expected string) error {
	ctx, gitRepo, unlock, err := repo_module.LockWriteGitRepo(ctx, repo, gitRepo)
	if err != nil {
		return err
	}
	defer unlock()
	expected, notExist, err := CheckDeleteBranch(ctx, doer, repo, gitRepo, branchName, expected)
	if err != nil {
		return err
	}
	if DeleteBranchTestHook != nil {
		DeleteBranchTestHook(repo, branchName)
	}

	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if !notExist {
			if err := git_model.AddDeletedBranch(ctx, repo.ID, branchName, doer.ID); err != nil {
				return err
			}
		}
		data := map[string]any{"name": branchName, "commit": expected}
		if via, _ := ctx.Value(deleteViaKey{}).(string); via != "" {
			data["via"] = via
			if via == "cleanup" && !notExist {
				if err := git_model.MarkDeletedByCleanup(ctx, repo.ID, branchName); err != nil {
					return err
				}
			}
		}
		if err := repo_model.RecordRepoTarget(ctx, repo, audit_model.Event{
			Action: "repo.branch.deleted", TargetType: "branch", TargetName: branchName, Data: data,
		}); err != nil {
			return err
		}

		// compare-and-swap on the tip read above: a push in between is not deleted with its commits
		if err := gitRepo.DeleteBranch(branchName, git.DeleteBranchOptions{Force: true, ExpectedCommit: expected}); err != nil {
			return fmt.Errorf("%w: %w", errBranchSwap, err)
		}
		return nil
	}); err != nil {
		if errors.Is(err, errBranchSwap) {
			log.Warn("DeleteBranch %-v %s: %v", repo, branchName, err)
			// only a branch that moved is "new commits"; any other failure of git stays an error
			now, err2 := gitRepo.GetBranchCommitID(branchName)
			switch {
			case err2 == nil && now != expected:
				return ErrBranchHasNewCommits
			case git.IsErrNotExist(err2) || git.IsErrBranchNotExist(err2):
				return git.ErrBranchNotExist{Name: branchName} // deleted by someone else meanwhile
			}
		}
		return err
	}

	objectFormat := git.ObjectFormatFromName(repo.ObjectFormatName)

	// Don't return error below this
	if err := PushUpdate(
		&repo_module.PushUpdateOptions{
			RefFullName:  git.RefNameFromBranch(branchName),
			OldCommitID:  expected,
			NewCommitID:  objectFormat.EmptyObjectID().String(),
			PusherID:     doer.ID,
			PusherName:   doer.Name,
			RepoID:       repo.ID,
			RepoUserName: repo.OwnerName,
			RepoName:     repo.Name,
		},
	); err != nil {
		log.Error("Update: %v", err)
	}

	return nil
}

// KeptCode returns the reason code (a closed set) when err only says that the head branch was kept on purpose after
// a successful merge.
func KeptCode(err error) (string, bool) {
	if kept, ok := errors.AsType[ErrBranchKept](err); ok {
		return kept.Reason, true
	}
	switch {
	case errors.Is(err, ErrBranchIsDefault):
		return branchworkflow.KeptDefault, true
	case errors.Is(err, ErrBranchInUse):
		return branchworkflow.KeptOpenPR, true
	case errors.Is(err, ErrBranchHasNewCommits):
		return KeptNewCommits, true
	case errors.Is(err, git_model.ErrBranchIsProtected):
		return branchworkflow.KeptProtected, true
	case errors.Is(err, util.ErrPermissionDenied):
		return KeptPermission, true
	}
	return "", false
}

// IsBranchKept tells if err only says that the head branch was kept on purpose after a successful merge.
func IsBranchKept(err error) bool {
	_, ok := KeptCode(err)
	return ok
}

// BaseGovernsHeadBranch reports whether the branch settings of pr's base repository apply to its head branch: only
// within the base's fork family (#55), not in a head repository outside it or one that is gone.
func BaseGovernsHeadBranch(ctx context.Context, pr *issues_model.PullRequest) (bool, error) {
	if pr.HeadRepoID == pr.BaseRepoID {
		return true, nil
	}
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return false, err
	}
	if err := pr.LoadHeadRepo(ctx); err != nil || pr.HeadRepo == nil {
		return false, err
	}
	return repo_model.IsForkFamily(ctx, pr.HeadRepo, pr.BaseRepo)
}

// AlwaysDeletesHeadBranch reports whether the "always delete the branch after merge" mode of pr's base repository
// applies to its head branch (see BaseGovernsHeadBranch). A head branch the merger chose to delete is deleted
// whatever this says.
func AlwaysDeletesHeadBranch(ctx context.Context, pr *issues_model.PullRequest) (bool, error) {
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return false, err
	}
	always, err := branchworkflow.IsAlways(ctx, pr.BaseRepo)
	if err != nil || !always {
		return false, err
	}
	return BaseGovernsHeadBranch(ctx, pr)
}

// DeleteBranchAfterMerge deletes the head branch after a PR was merged associated with the head branch.
func DeleteBranchAfterMerge(ctx context.Context, doer *user_model.User, pr *issues_model.PullRequest, headRepo *git.Repository) error {
	// The head branch of an AGit pull request ("<user>/<topic>") is not a real branch and can match an unrelated one.
	if pr.Flow == issues_model.PullRequestFlowAGit {
		return nil
	}

	// Ensure the doer has write permissions to the head repository of the branch it wants to delete.
	perm, err := access.GetUserRepoPermission(ctx, pr.HeadRepo, doer)
	if err != nil {
		return err
	}
	if !perm.CanWrite(unit.TypeCode) {
		return util.NewPermissionDeniedErrorf("Must have write permission to the head repository")
	}

	// Never delete the default, development, production, release or a protected branch of the repository that owns it.
	// This runs after the permission check: the model of a repository the doer can't write is not told to them.
	reason, err := branchworkflow.KeptReason(ctx, pr.HeadRepo, pr.HeadBranch, false)
	if err != nil {
		return err
	}
	if reason != "" {
		// under "Always" the merger didn't choose the deletion, so reviewers are told why it didn't happen
		if always, err := AlwaysDeletesHeadBranch(ctx, pr); err == nil && always && reason != branchworkflow.KeptDefault {
			if _, err := issues_model.CreateAutoMergeComment(ctx, issues_model.CommentTypePRBranchKept, pr, doer, issues_model.AutoMergeInfo{Reason: reason}); err != nil {
				log.Error("DeleteBranchAfterMerge: %v", err)
			}
		}
		return ErrBranchKept{reason}
	}

	// Don't cleanup when there are other PR's that use this branch as head branch.
	exist, err := issues_model.HasUnmergedPullRequestsByHeadInfo(ctx, pr.HeadRepoID, pr.HeadBranch)
	if err != nil {
		return err
	}
	if exist {
		return ErrBranchInUse
	}

	// Open PRs based on this branch are retargeted (or closed, across repositories) when it's deleted, but only if retargeting is enabled.
	if !setting.Repository.PullRequest.RetargetChildrenOnMerge {
		children, err := issues_model.GetUnmergedPullRequestsByBaseInfo(ctx, pr.HeadRepoID, pr.HeadBranch)
		if err != nil {
			return err
		}
		if len(children) > 0 {
			return ErrBranchInUse
		}
	}

	// Don't delete a branch that was pushed to after the merge; the PR ref lives in the base repository.
	baseRepo := headRepo
	if pr.BaseRepoID != pr.HeadRepoID {
		if err := pr.LoadBaseRepo(ctx); err != nil {
			return err
		}
		if baseRepo, err = gitrepo.OpenRepository(ctx, pr.BaseRepo); err != nil {
			return err
		}
		defer baseRepo.Close()
	}
	prHead, err := baseRepo.GetRefCommitID(pr.GetGitRefName())
	if err != nil {
		return err
	}
	branchHead, err := headRepo.GetBranchCommitID(pr.HeadBranch)
	if err != nil {
		return err
	}
	if prHead != branchHead {
		return ErrBranchHasNewCommits
	}

	if err := pull_service.RetargetChildrenOnMerge(ctx, doer, pr); err != nil {
		if errors.Is(err, pull_service.ErrChildPullsNotRetargeted) {
			return ErrBranchInUse // an open pull request still needs this branch
		}
		return err
	}
	if err := DeleteBranch(ctx, doer, pr.HeadRepo, headRepo, pr.HeadBranch, prHead); err != nil {
		return err
	}

	if err := issues_model.AddDeletePRBranchComment(ctx, doer, pr.BaseRepo, pr.Issue.ID, pr.HeadBranch); err != nil {
		// Do not fail here as branch has already been deleted
		log.Error("DeleteBranchAfterMerge: %v", err)
	}

	return nil
}

type BranchSyncOptions struct {
	RepoID int64
}

// branchSyncQueue represents a queue to handle branch sync jobs.
var branchSyncQueue *queue.WorkerPoolQueue[*BranchSyncOptions]

func handlerBranchSync(items ...*BranchSyncOptions) []*BranchSyncOptions {
	for _, opts := range items {
		_, err := repo_module.SyncRepoBranches(graceful.GetManager().ShutdownContext(), opts.RepoID, 0)
		if err != nil {
			log.Error("syncRepoBranches [%d] failed: %v", opts.RepoID, err)
		}
	}
	return nil
}

func addRepoToBranchSyncQueue(repoID int64) error {
	return branchSyncQueue.Push(&BranchSyncOptions{
		RepoID: repoID,
	})
}

func initBranchSyncQueue(ctx context.Context) error {
	branchSyncQueue = queue.CreateUniqueQueue(ctx, "branch_sync", handlerBranchSync)
	if branchSyncQueue == nil {
		return errors.New("unable to create branch_sync queue")
	}
	go graceful.GetManager().RunWithCancel(branchSyncQueue)

	return nil
}

func AddAllRepoBranchesToSyncQueue(ctx context.Context) error {
	if err := db.Iterate(ctx, builder.Eq{"is_empty": false}, func(ctx context.Context, repo *repo_model.Repository) error {
		return addRepoToBranchSyncQueue(repo.ID)
	}); err != nil {
		return fmt.Errorf("run sync all branches failed: %v", err)
	}
	return nil
}

func SetRepoDefaultBranch(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, newBranchName string) error {
	ctx, gitRepo, unlock, err := repo_module.LockWriteGitRepo(ctx, repo, gitRepo)
	if err != nil {
		return err
	}
	defer unlock()
	if repo.DefaultBranch == newBranchName {
		return nil
	}

	if !gitRepo.IsBranchExist(newBranchName) {
		return git_model.ErrBranchNotExist{
			BranchName: newBranchName,
		}
	}

	oldDefaultBranchName := repo.DefaultBranch
	repo.DefaultBranch = newBranchName
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := repo_model.RecordRepoChange(ctx, repo); err != nil {
			return err
		}
		if err := repo_model.UpdateDefaultBranch(ctx, repo); err != nil {
			return err
		}
		if err := git_model.FollowDefaultBranch(ctx, repo); err != nil {
			return err
		}

		if err := actions_model.DeleteScheduleTaskByRepo(ctx, repo.ID); err != nil {
			log.Error("DeleteCronTaskByRepo: %v", err)
		}
		// cancel running cron jobs of this repository and delete old schedules
		if err := actions_service.CancelPreviousJobs(
			ctx,
			repo.ID,
			oldDefaultBranchName,
			"",
			webhook_module.HookEventSchedule,
		); err != nil {
			log.Error("CancelPreviousJobs: %v", err)
		}

		return gitrepo.SetDefaultBranch(ctx, repo, newBranchName)
	}); err != nil {
		return err
	}

	notify_service.ChangeDefaultBranch(ctx, repo)

	return nil
}
