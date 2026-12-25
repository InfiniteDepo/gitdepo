// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package internal

import (
	"bufio"
	"context"
	"io"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/analyze"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/setting"
)

// WantsContent tells if an indexer reads the content of f: it skips vendored files (REPO_INDEXER_EXCLUDE_VENDORED)
// and files over MAX_FILE_SIZE before it asks for their blob.
func WantsContent(f FileUpdate) bool {
	return !(setting.Indexer.ExcludeVendored && analyze.IsVendor(f.Filename)) && f.Size <= setting.Indexer.MaxIndexerFileSize
}

// RemoteBlobBatch is set by the code indexer: on a search pod (REPO_INDEXER_CONTENT_URL) the blobs are read
// through the instances.
var RemoteBlobBatch func(ctx context.Context, repo *repo_model.Repository, commit string, files []FileUpdate, fn func(io.Writer, *bufio.Reader) error) error

// WithBlobBatch runs fn with a `git cat-file --batch` of repo's blobs. fn asks, in order, for the blobs of the files
// at commit that WantsContent, and only those: on a search pod the batch is a stream of exactly these, from the
// instances, since a pod never reads the repository volume.
func WithBlobBatch(ctx context.Context, repo *repo_model.Repository, commit string, files []FileUpdate, fn func(io.Writer, *bufio.Reader) error) error {
	if setting.Indexer.RepoContentURL != "" && RemoteBlobBatch != nil {
		return RemoteBlobBatch(ctx, repo, commit, files, fn)
	}
	r, err := gitrepo.OpenRepository(ctx, repo)
	if err != nil {
		return err
	}
	defer r.Close()
	return r.WithCatFileBatch(ctx, fn)
}
