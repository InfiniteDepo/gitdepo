// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"fmt"
	"io"
	"time"

	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
)

// FileInfo describes a file of a commit. It never changes for a commit ID and a path.
type FileInfo struct {
	ID           string    // of its blob
	Size         int64     // in bytes
	Symlink      bool      // the content is the target of a symbolic link
	LastModified time.Time // when the last commit that changed the path was made
}

// GetFile returns the file at treePath in a commit, ErrNotExist when there is none or it is a directory or a submodule.
func (repo *Repository) GetFile(commitID, treePath string) (*FileInfo, *Blob, error) {
	commit, err := repo.GetCommit(commitID)
	if err != nil {
		return nil, nil, err
	}
	entry, err := commit.GetTreeEntryByPath(treePath)
	if err != nil {
		return nil, nil, err
	}
	if entry.IsDir() || entry.IsSubmodule() {
		return nil, nil, ErrNotExist{ID: commitID, RelPath: treePath}
	}
	last, err := repo.GetTreePathLatestCommit(commit.ID.String(), treePath)
	if err != nil {
		return nil, nil, err
	}
	blob := entry.Blob()
	return &FileInfo{ID: blob.ID.String(), Size: blob.Size(), Symlink: entry.IsLink(), LastModified: last.Committer.When}, blob, nil
}

// WriteFile writes the file at treePath in a commit to w: its FileInfo as one line of JSON, then its content.
func (repo *Repository) WriteFile(commitID, treePath string, w io.Writer) error {
	info, blob, err := repo.GetFile(commitID, treePath)
	if err != nil {
		return err
	}
	line, err := json.Marshal(info)
	if err != nil {
		return err
	}
	if _, err := w.Write(append(line, '\n')); err != nil {
		return err
	}
	return blob.writeTo(w)
}

// WriteBlob writes the content of a blob to w.
func (repo *Repository) WriteBlob(blobID string, w io.Writer) error {
	blob, err := repo.GetBlob(blobID)
	if err != nil {
		return err
	}
	return blob.writeTo(w)
}

// WriteSizedBlob writes the ID and the size of a blob on a line, then its content.
func (repo *Repository) WriteSizedBlob(blobID string, w io.Writer) error {
	blob, err := repo.GetBlob(blobID)
	if err != nil {
		return err
	}
	rc, err := blob.DataAsync() // also finds the size, and that there is no such object
	if err != nil {
		return err
	}
	defer rc.Close()
	if _, err := fmt.Fprintf(w, "%s %d\n", blob.ID, blob.Size()); err != nil {
		return err
	}
	_, err = io.Copy(w, rc)
	return err
}

func (b *Blob) writeTo(w io.Writer) error {
	rc, err := b.DataAsync()
	if err != nil {
		return err
	}
	defer func() {
		if err := rc.Close(); err != nil {
			log.Error("Close of blob %s: %v", b.ID, err)
		}
	}()
	_, err = io.Copy(w, rc)
	return err
}
