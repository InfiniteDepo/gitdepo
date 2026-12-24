// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package utils

import (
	"slices"
	"strings"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/services/context"
)

// RepoByPathInOwner resolves a repository of the owner by its path within it, "project/repo" or "repo"
// (Repository.PathInOwner), with repo_model.GetRepositoryByRef, so a root repository never stands in for a
// repository in a project of the same leaf name. A malformed path is ErrRepoNotExist too.
func RepoByPathInOwner(ctx *context.APIContext, ownerName, path string) (*repo_model.Repository, error) {
	parts := strings.Split(path, "/")
	if len(parts) > 2 || slices.Contains(parts, "") {
		return nil, repo_model.ErrRepoNotExist{Name: path}
	}
	group := ""
	if len(parts) == 2 {
		group = parts[0]
	}
	return repo_model.GetRepositoryByRef(ctx, ownerName, group, parts[len(parts)-1])
}
