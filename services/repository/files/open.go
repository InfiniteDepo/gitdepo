// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package files

import (
	"bufio"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"path"
	"time"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
)

// File is a file of a commit to serve: what it is, and its content once Open is called. Close ends its use.
type File struct {
	git.FileInfo
	Name string

	open func() (io.ReadCloser, error)
	body io.ReadCloser
}

// Open returns the content. It can be read once and is closed by Close.
func (f *File) Open() (io.Reader, error) {
	if f.body == nil {
		body, err := f.open()
		if err != nil {
			return nil, err
		}
		f.body = body
	}
	return f.body, nil
}

// Close ends the read of the content, also of one that wasn't read to its end or at all.
func (f *File) Close() {
	if f.body != nil {
		if err := f.body.Close(); err != nil {
			log.Error("Close of file %s: %v", f.Name, err)
		}
	}
}

// BlobFile is a File for a blob of an open repository. lastModified may be nil.
func BlobFile(blob *git.Blob, lastModified *time.Time) *File {
	f := &File{FileInfo: git.FileInfo{ID: blob.ID.String(), Size: blob.Size()}, Name: blob.Name(), open: blob.DataAsync}
	if lastModified != nil {
		f.LastModified = *lastModified
	}
	return f
}

// OpenFile returns the file at treePath in the commit commitID (a full ID), git.ErrNotExist when there is none or it is
// a directory or a submodule. The caller has checked permissions. For a repository on a routed share its Git pod reads
// it with one operation; what the file is (not its content) is kept in the cache, so the next request for it doesn't
// search the history again, and one for a file the client already has needs no call to the pod.
func OpenFile(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID, treePath string) (*File, error) {
	if !gitpod.Routed(repo.StorageShare) {
		info, blob, err := gitRepo.GetFile(commitID, treePath)
		if err != nil {
			return nil, err
		}
		return &File{FileInfo: *info, Name: blob.Name(), open: blob.DataAsync}, nil
	}

	f := &File{Name: path.Base(treePath)}
	key := fmt.Sprintf("file_info:%d:%s:%x", repo.ID, commitID, sha256.Sum256([]byte(treePath)))
	conn := cache.GetCache()
	if conn != nil {
		if cached, ok := conn.Get(key).(string); ok && json.Unmarshal([]byte(cached), &f.FileInfo) == nil {
			f.open = func() (io.ReadCloser, error) {
				return runFileOp(ctx, repo, gitRepo, gitpod.Op{Name: gitpod.OpBlob, Commit: f.ID}), nil
			}
			return f, nil
		}
	}

	body := runFileOp(ctx, repo, gitRepo, gitpod.Op{Name: gitpod.OpFile, Commit: commitID, Path: treePath})
	line, err := body.r.ReadString('\n')
	if err == nil {
		err = json.Unmarshal([]byte(line), &f.FileInfo)
	} else if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		_ = body.Close()
		return nil, err
	}
	f.body = body
	if conn != nil && setting.CacheService.LastCommit.TTL > 0 {
		if err := conn.Put(key, line, setting.LastCommitCacheTTLSeconds()); err != nil {
			log.Error("Unable to cache the details of a file of %-v: %v", repo, err)
		}
	}
	return f, nil
}

// fileOp is the output of an operation while it runs.
type fileOp struct {
	r    *bufio.Reader
	stop func()
}

func (o *fileOp) Read(p []byte) (int, error) { return o.r.Read(p) }

// Close ends the operation if it still runs and waits for it: the fallback uses the request's open repository.
func (o *fileOp) Close() error {
	o.stop()
	return nil
}

func runFileOp(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, op gitpod.Op) *fileOp {
	ctx, cancel := context.WithCancel(ctx)
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.CloseWithError(gitpod.RunOp(ctx, repo.StorageShare, repo.StorageFolder, false, op, false, w, func() error {
			if op.Name == gitpod.OpBlob {
				return gitRepo.WriteBlob(op.Commit, w)
			}
			return gitRepo.WriteFile(op.Commit, op.Path, w)
		}))
	}()
	return &fileOp{r: bufio.NewReader(r), stop: func() {
		cancel()
		_ = r.Close()
		<-done
	}}
}
