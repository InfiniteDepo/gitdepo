// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"context"
	"slices"

	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
)

// maxRescopedCommits is how many added and how many removed commits a timeline entry lists.
const maxRescopedCommits = 100

// pushActionContent returns the commits of a push to a pull request from oldCommitID to newCommitID, in repo (its
// base repository). Commits of baseBranch are left out. A force push (oldCommit isn't on the new head) records the
// old and new head and the commits it added and removed.
func pushActionContent(ctx context.Context, repo *repo_model.Repository, oldCommitID, newCommitID, baseBranch string) (data issues_model.PushActionContent, err error) {
	gitRepo, closer, err := gitrepo.RepositoryFromContextOrOpen(ctx, repo)
	if err != nil {
		return data, err
	}
	defer closer.Close()

	oldCommit, err := gitRepo.GetCommit(oldCommitID)
	if err != nil {
		return data, err
	}

	newCommit, err := gitRepo.GetCommit(newCommitID)
	if err != nil {
		return data, err
	}

	data.IsForcePush, err = newCommit.IsForcePush(oldCommitID)
	if err != nil {
		return data, err
	}

	if data.IsForcePush {
		data.CommitIDs = []string{oldCommitID, newCommitID}
		// the push is recorded even when its commits can't be listed
		if added, removed, more, err := gitRepo.RescopedCommits(oldCommitID, newCommitID, git.BranchPrefix+baseBranch, maxRescopedCommits, nil); err != nil {
			log.Error("RescopedCommits %s..%s: %v", oldCommitID, newCommitID, err)
		} else {
			data.AddedCommitIDs, data.RemovedCommitIDs, data.More = added, removed, more
		}
		return data, nil
	}

	// Find commits between new and old commit excluding base branch commits
	commits, err := gitRepo.CommitsBetweenNotBase(newCommit, oldCommit, baseBranch)
	if err != nil {
		return data, err
	}

	data.CommitIDs = make([]string, 0, len(commits))
	for _, c := range slices.Backward(commits) {
		data.CommitIDs = append(data.CommitIDs, c.ID.String())
	}

	return data, nil
}

// CreatePushPullComment create push code to pull base comment
func CreatePushPullComment(ctx context.Context, pusher *user_model.User, pr *issues_model.PullRequest, oldCommitID, newCommitID string) (comment *issues_model.Comment, err error) {
	if pr.HasMerged || oldCommitID == "" || newCommitID == "" {
		return nil, nil
	}

	ops := &issues_model.CreateCommentOptions{
		Type: issues_model.CommentTypePullRequestPush,
		Doer: pusher,
		Repo: pr.BaseRepo,
	}

	data, err := pushActionContent(ctx, pr.BaseRepo, oldCommitID, newCommitID, pr.BaseBranch)
	if err != nil {
		return nil, err
	}

	if err := pr.LoadIssue(ctx); err != nil {
		return nil, err
	}

	ops.Issue = pr.Issue

	dataJSON, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}

	ops.Content = string(dataJSON)

	comment, err = issues_model.CreateComment(ctx, ops)

	return comment, err
}
