// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package files

import (
	"context"
	"io"
	"slices"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
)

// CommitList returns the commits of a history that opts ask for (opts.Commit and opts.Not are full commit IDs); see
// git.Repository.GetCommitList. The caller has checked permissions. For a repository on a routed share its Git pod
// lists them with one operation, without waking it; a pod that fails or whose answer is cut off makes the main
// instance list them itself. With opts.Links the request knows afterwards which words of the commits' messages are
// IDs of objects, so rendering the messages asks nothing more.
func CommitList(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, opts git.CommitListOptions) (*git.CommitList, error) {
	list, err := readOp(ctx, repo, gitRepo, gitpod.CommitsOp(opts), func(r io.Reader) (*git.CommitList, error) {
		return git.ReadCommitList(gitRepo, r)
	})
	if err != nil || !opts.Links {
		return list, err
	}
	messages := make([]string, 0, len(list.IDs))
	for _, c := range list.Commits() {
		messages = append(messages, c.CommitMessage)
	}
	for _, word := range git.HashWords(messages...) {
		cache.SetContextData(ctx, "object_exists", objectKey{repo.ID, word}, slices.Contains(list.Objects, word))
	}
	return list, nil
}
