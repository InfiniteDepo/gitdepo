// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	issue_service "forgejo.org/services/issue"
	"forgejo.org/services/repopaths"
	files_service "forgejo.org/services/repository/files"
)

// CacheRef cachhe last commit information of the branch or the tag
func CacheRef(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, fullRefName git.RefName) error {
	commit, err := gitRepo.GetCommit(fullRefName.String())
	if err != nil {
		return err
	}

	if gitRepo.LastCommitCache == nil {
		commitsCount, err := cache.GetInt64(repo.GetCommitsCountCacheKey(fullRefName.ShortName(), true), commit.CommitsCount)
		if err != nil {
			return err
		}
		gitRepo.LastCommitCache = git.NewLastCommitCache(commitsCount, repo.FullName(), gitRepo, cache.GetCache())
	}

	if gitRepo.LastCommitCache != nil && gitpod.Routed(repo.StorageShare) {
		// The home page of a repository on a routed share is read by its Git pod, which doesn't have this cache: keep
		// what it shows of the root instead.
		view, err := files_service.OpenView(ctx, repo, gitRepo, commit.ID.String(), "", "", true)
		if err != nil {
			return err
		}
		view.Close()
	}
	if gitpod.Routed(repo.StorageShare) && fullRefName.IsBranch() && fullRefName.BranchName() == repo.DefaultBranch {
		// The files pages read of the default branch are kept too, so a page makes no call to the pod for them.
		if _, err := repopaths.DefaultBranchSettings(ctx, repo, gitRepo); err != nil && !git.IsErrNotExist(err) {
			return err
		}
		issue_service.TemplateSource(ctx, repo, gitRepo, func(*issue_service.TemplateFiles) bool { return true })
	}

	return commit.CacheCommit(ctx)
}
