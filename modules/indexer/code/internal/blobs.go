// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package internal

import (
	"bufio"
	"context"
	"io"
	"sync/atomic"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/analyze"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/setting"
)

// WantsContent tells if an indexer reads the content of f: it skips vendored files (REPO_INDEXER_EXCLUDE_VENDORED)
// and files over MAX_FILE_SIZE (on a search pod, also over the instances' MAX_FILE_SIZE) before it asks for their
// blob.
func WantsContent(f FileUpdate) bool {
	return !(setting.Indexer.ExcludeVendored && analyze.IsVendor(f.Filename)) && f.Size <= MaxFileSize()
}

// MaxFileSize is the largest file the indexers read: MAX_FILE_SIZE, on a search pod at most the instances' one.
func MaxFileSize() int64 {
	limit := setting.Indexer.MaxIndexerFileSize
	if remote := RemoteMaxFileSize.Load(); remote > 0 && setting.Indexer.RepoContentURL != "" {
		limit = min(limit, remote)
	}
	return limit
}

// RemoteMaxFileSize is the MAX_FILE_SIZE of the instances a search pod reads through, as they last reported it:
// they serve no larger blob, so a pod with a larger limit skips such files like any file over its own.
var RemoteMaxFileSize atomic.Int64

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
