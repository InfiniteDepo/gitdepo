// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"context"
	"strings"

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

// RefCommitID returns the commit a name stands for, as git reads a name (a full commit ID, else a tag, else a
// branch), and what the name is (git.ObjectTag before git.ObjectBranch before git.ObjectCommit, as
// git.Repository.GetRefType), from the database alone; "" when the database doesn't know: an abbreviated ID, HEAD,
// a full ref name, an expression such as main~1, or a branch or tag it doesn't have.
func RefCommitID(ctx context.Context, repo *repo_model.Repository, ref string) (string, git.ObjectType) {
	tag, branch := TagCommitID(ctx, repo, ref), BranchCommitID(ctx, repo, ref)
	kind := git.ObjectCommit
	if tag != "" {
		kind = git.ObjectTag
	} else if branch != "" {
		kind = git.ObjectBranch
	}
	switch {
	case fullCommitID(repo, ref):
		return ref, kind
	case tag != "":
		return tag, kind
	}
	return branch, kind
}

// RefCommitIDInPath is RefCommitID for a path that may start with the name of a branch, else of a tag, else with
// HEAD, and is a path in the default branch otherwise: it returns the commit and the path in it, and "" for a path
// whose first part is as long as a full commit ID.
func RefCommitIDInPath(ctx context.Context, repo *repo_model.Repository, path string) (id, treePath string) {
	parts := strings.Split(path, "/")
	for _, commitID := range []func(context.Context, *repo_model.Repository, string) string{BranchCommitID, TagCommitID} {
		for i := range parts {
			if id := commitID(ctx, repo, strings.Join(parts[:i+1], "/")); id != "" {
				return id, strings.Join(parts[i+1:], "/")
			}
		}
	}
	if len(parts[0]) == git.ObjectFormatFromName(repo.ObjectFormatName).FullLength() {
		return "", "" // anything as long as an ID, capitals too: only the repository knows whether a commit has it
	}
	if parts[0] == "HEAD" {
		path = strings.Join(parts[1:], "/")
	}
	return BranchCommitID(ctx, repo, repo.DefaultBranch), path
}
