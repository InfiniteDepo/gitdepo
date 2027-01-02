// Copyright 2024 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package gitrepo

import (
	"context"

	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
)

// GetBranchesByPath returns a branch by its path
// if limit = 0 it will not limit
func GetBranchesByPath(ctx context.Context, repo Repository, skip, limit int) ([]*git.Branch, int, error) {
	gitRepo, err := OpenRepository(ctx, repo)
	if err != nil {
		return nil, 0, err
	}
	defer gitRepo.Close()

	return gitRepo.GetBranches(skip, limit)
}

func GetBranchCommitID(ctx context.Context, repo Repository, branch string) (string, error) {
	gitRepo, err := OpenRepository(ctx, repo)
	if err != nil {
		return "", err
	}
	defer gitRepo.Close()

	return gitRepo.GetBranchCommitID(branch)
}

// storageLocated is a repository that knows its share and folder (repo_model.Repository).
type storageLocated interface {
	StorageLocation() (share, folder string)
}

// SetDefaultBranch sets default branch of repository. One in blob storage (gitpod.BlobContainer, on a share with Git
// pods) has no copy here: a Git pod changes it there, and it is stored once this returns nil.
func SetDefaultBranch(ctx context.Context, repo Repository, name string) error {
	if r, ok := repo.(storageLocated); ok && gitpod.BlobContainer != nil {
		if share, folder := r.StorageLocation(); gitpod.Routed(share) {
			return gitpod.SetHead(ctx, share, folder, name)
		}
	}
	_, _, err := git.NewCommand(ctx, "symbolic-ref", "HEAD").
		AddDynamicArguments(git.BranchPrefix + name).
		RunStdString(&git.RunOpts{Dir: repoPath(repo)})
	return err
}

// GetDefaultBranch gets default branch of repository.
func GetDefaultBranch(ctx context.Context, repo Repository) (string, error) {
	return git.GetDefaultBranch(ctx, repoPath(repo))
}

func GetWikiDefaultBranch(ctx context.Context, repo Repository) (string, error) {
	return git.GetDefaultBranch(ctx, wikiPath(repo))
}
