// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"context"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
)

// BranchCommitID returns the full ID of the commit at the head of the branch as the database has it, which a push
// updates before it ends, and "" when the database has no such branch: only git then knows whether there is one. It
// lets a page of a repository on a routed share name its commit without opening the repository.
func BranchCommitID(ctx context.Context, repo *repo_model.Repository, name string) string {
	branch, err := GetBranch(ctx, repo.ID, name)
	if err != nil || branch.IsDeleted || branch.Name != name || !fullCommitID(repo, branch.CommitID) {
		return ""
	}
	return branch.CommitID
}

// TagCommitID is BranchCommitID for a tag. The database learns of a pushed tag a moment after the push, so a tag
// that was just moved can still have its earlier commit here.
func TagCommitID(ctx context.Context, repo *repo_model.Repository, name string) string {
	rel, err := repo_model.GetRelease(ctx, repo.ID, name)
	if err != nil || rel.IsDraft || rel.TagName != name || !fullCommitID(repo, rel.Sha1) {
		return ""
	}
	return rel.Sha1
}

func fullCommitID(repo *repo_model.Repository, id string) bool {
	format := git.ObjectFormatFromName(repo.ObjectFormatName)
	return len(id) == format.FullLength() && format.IsValid(id)
}
