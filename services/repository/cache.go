// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repository

import (
	"context"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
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

	return commit.CacheCommit(ctx)
}
