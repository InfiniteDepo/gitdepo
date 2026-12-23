// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package files

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"forgejo.org/models"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/base"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	issue_service "forgejo.org/services/issue"
	"forgejo.org/services/pull"
)

// CherryPick cherrypicks or reverts a commit to the given repository
func CherryPick(ctx context.Context, repo *repo_model.Repository, doer *user_model.User, revert bool, opts *ApplyDiffPatchOptions) (*structs.FileResponse, error) {
	if err := opts.Validate(ctx, repo, doer); err != nil {
		return nil, err
	}
	message := strings.TrimSpace(opts.Message)

	author, committer := GetAuthorAndCommitterUsers(opts.Author, opts.Committer, doer)

	t, err := NewTemporaryUploadRepository(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer t.Close()
	if err := t.Clone(opts.OldBranch, false); err != nil {
		return nil, err
	}
	if err := t.SetDefaultIndex(); err != nil {
		return nil, err
	}
	if err := t.RefreshIndex(); err != nil {
		return nil, err
	}

	// Get the commit of the original branch
	commit, err := t.GetBranchCommit(opts.OldBranch)
	if err != nil {
		return nil, err // Couldn't get a commit for the branch
	}

	// Assigned LastCommitID in opts if it hasn't been set
	if opts.LastCommitID == "" {
		opts.LastCommitID = commit.ID.String()
	} else {
		lastCommitID, err := t.gitRepo.ConvertToGitID(opts.LastCommitID)
		if err != nil {
			return nil, fmt.Errorf("CherryPick: Invalid last commit ID: %w", err)
		}
		opts.LastCommitID = lastCommitID.String()
		if commit.ID.String() != opts.LastCommitID {
			return nil, models.ErrCommitIDDoesNotMatch{
				GivenCommitID:   opts.LastCommitID,
				CurrentCommitID: opts.LastCommitID,
			}
		}
	}

	commit, err = t.GetCommit(strings.TrimSpace(opts.Content))
	if err != nil {
		return nil, err
	}
	parent, err := commit.ParentID(0)
	if err != nil {
		parent = git.ObjectFormatFromName(repo.ObjectFormatName).EmptyTree()
	}

	base, right := parent.String(), commit.ID.String()
	if opts.ParentCommitID != "" {
		base = opts.ParentCommitID
	}

	if revert {
		right, base = base, right
	}

	var treeHash string
	if git.SupportGitMergeTree {
		var conflict bool
		treeHash, conflict, _, err = pull.MergeTree(ctx, t.gitRepo, base, opts.LastCommitID, right, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to three-way merge %s onto %s: %w", right, opts.OldBranch, err)
		}

		if conflict {
			return nil, models.ErrMergeConflicts{Err: errors.New("failed to merge due to conflicts")}
		}
	} else {
		description := fmt.Sprintf("CherryPick %s onto %s", right, opts.OldBranch)
		conflict, _, err := pull.AttemptThreeWayMerge(ctx, t.gitRepo, base, opts.LastCommitID, right, description)
		if err != nil {
			return nil, fmt.Errorf("failed to three-way merge %s onto %s: %w", right, opts.OldBranch, err)
		}

		if conflict {
			return nil, models.ErrMergeConflicts{Err: errors.New("failed to merge due to conflicts")}
		}

		treeHash, err = t.WriteTree()
		if err != nil {
			// likely non-sensical tree due to merge conflicts...
			return nil, err
		}
	}

	// Now commit the tree
	var commitHash string
	if opts.Dates != nil {
		commitHash, err = t.CommitTreeWithDate("HEAD", author, committer, treeHash, message, opts.Signoff, opts.Dates.Author, opts.Dates.Committer)
	} else {
		commitHash, err = t.CommitTree("HEAD", author, committer, treeHash, message, opts.Signoff)
	}
	if err != nil {
		return nil, err
	}

	// Then push this tree to NewBranch
	if err := t.Push(doer, commitHash, opts.NewBranch, false); err != nil {
		return nil, err
	}

	commit, err = t.GetCommit(commitHash)
	if err != nil {
		return nil, err
	}

	fileCommitResponse, _ := GetFileCommitResponse(repo, commit) // ok if fails, then will be nil
	verification := GetPayloadCommitVerification(ctx, commit)
	fileResponse := &structs.FileResponse{
		Commit:       fileCommitResponse,
		Verification: verification,
	}

	return fileResponse, nil
}

// RevertPullRequest pushes a branch that reverts the merged pull request pr onto the current
// tip of its base branch, and opens a pull request from it. Nothing is created on conflicts.
func RevertPullRequest(ctx context.Context, doer *user_model.User, gitRepo *git.Repository, pr *issues_model.PullRequest) (*issues_model.PullRequest, error) {
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return nil, err
	}
	if err := pr.LoadIssue(ctx); err != nil {
		return nil, err
	}
	repo := pr.BaseRepo
	if err := repo.MustNotBeArchived(); err != nil {
		return nil, err
	}
	if !repo.CanCreateBranch() {
		return nil, util.NewPermissionDeniedErrorf("cannot create branches in this repository")
	}

	revertBase, err := pull.GetRevertBase(gitRepo, pr)
	if err != nil {
		return nil, err
	}
	if revertBase == "" {
		return nil, util.NewInvalidArgumentErrorf("pull request can't be reverted automatically")
	}
	if ok, err := gitRepo.IsCommitInBranch(pr.MergedCommitID, pr.BaseBranch); err != nil {
		return nil, err
	} else if !ok {
		return nil, util.NewInvalidArgumentErrorf("pull request can't be reverted automatically: its merge commit is not in %s", pr.BaseBranch)
	}

	// Keep the whole title within the 255 runes an issue title may have.
	title := `Revert "` + base.EllipsisString(pr.Issue.Title, 255-len(`Revert ""`)) + `"`
	branch := pull.RevertBranchName(pr)
	// refuse before the revert branch is pushed: a retry would fail with "branch already exists"
	if err := issue_service.CheckPRTitleRule(ctx, repo, pr.BaseBranch, title, false); err != nil {
		return nil, err
	}
	if _, err := CherryPick(ctx, repo, doer, true, &ApplyDiffPatchOptions{
		OldBranch:      pr.BaseBranch,
		NewBranch:      branch,
		Content:        pr.MergedCommitID,
		ParentCommitID: revertBase,
		Message:        fmt.Sprintf("%s\n\nThis reverts pull request #%d (%s).", title, pr.Index, pr.MergedCommitID),
	}); err != nil {
		return nil, err
	}

	issue := &issues_model.Issue{
		RepoID:   repo.ID,
		Repo:     repo,
		Title:    title,
		PosterID: doer.ID,
		Poster:   doer,
		IsPull:   true,
		Content:  fmt.Sprintf("This reverts #%d.\n\nReason: ", pr.Index),
	}
	revert := &issues_model.PullRequest{
		HeadRepoID: repo.ID,
		BaseRepoID: repo.ID,
		HeadRepo:   repo,
		BaseRepo:   repo,
		HeadBranch: branch,
		BaseBranch: pr.BaseBranch,
		Type:       issues_model.PullRequestGitea,
	}
	if err := pull.NewPullRequest(ctx, repo, issue, nil, nil, revert, nil); err != nil {
		return nil, err
	}
	if _, err := issues_model.CreateComment(ctx, &issues_model.CreateCommentOptions{
		Type:       issues_model.CommentTypeRevertOpened,
		Doer:       doer,
		Repo:       repo,
		Issue:      pr.Issue,
		RefRepoID:  repo.ID,
		RefIssueID: issue.ID,
		RefIsPull:  true,
	}); err != nil {
		log.Error("CreateComment revert opened for %-v: %v", pr, err)
	}
	revert.Issue = issue
	return revert, nil
}
