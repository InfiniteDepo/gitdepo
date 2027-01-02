// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package files

import (
	"context"
	"io"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
)

// Blame returns the blame of treePath in the commit commitID (a full ID); see git.Repository.GetBlame. The caller has
// checked permissions. For a repository on a routed share its Git pod blames it with one operation, without waking it;
// a pod that fails or whose answer is cut off makes the main instance blame the file itself.
func Blame(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID, treePath string, opts git.BlameOptions) (*git.Blame, error) {
	return readOp(ctx, repo, gitRepo, gitpod.BlameOp(commitID, treePath, opts), func(r io.Reader) (*git.Blame, error) {
		return git.ReadBlame(gitRepo, r)
	})
}
