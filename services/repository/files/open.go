// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package files

import (
	"bufio"
	"bytes"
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

// View is what a page of the code shows of a path in a commit for a reader, with the content of a folder's README
// once ReadmeContent is called. Close ends its use.
type View struct {
	*git.View
	Readme *git.ViewReadme // of a folder, nil when it has none

	open func() (io.ReadCloser, error)
	body io.ReadCloser
}

// ReadmeContent returns the content of the README of a view that has one. It can be read once and is closed by Close.
func (v *View) ReadmeContent() (io.Reader, error) {
	if v.body == nil {
		body, err := v.open()
		if err != nil {
			return nil, err
		}
		v.body = body
	}
	return v.body, nil
}

// Close ends the read of the README, also of one that wasn't read to its end or at all.
func (v *View) Close() {
	if v.body != nil {
		_ = v.body.Close()
	}
}

// A view is kept in the cache up to maxCachedView, for at most viewCacheTTL: any commit and folder a reader opens is a
// view of its own, so what readers can make the cache hold is what they open in that time.
const (
	maxCachedView = 256 << 10
	viewCacheTTL  = time.Hour
)

// OpenView returns the view of treePath ("" for the root) in the commit commitID (a full ID), git.ErrNotExist when
// the commit has no such path; see git.Repository.GetView. The caller has checked permissions. For a repository on a
// routed share its Git pod reads it with one operation. A complete view of a folder (not the content of its README)
// is kept in the cache, for readers of every language, so the next request for it only asks the pod for the README. A pod that fails midway makes
// the main instance read the rest, or all of it, itself.
func OpenView(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID, treePath, lang string, full bool) (*View, error) {
	if !gitpod.ValidLanguage(lang) {
		lang = ""
	}
	readmeBlob := func(v *View) (io.ReadCloser, error) {
		blob, err := gitRepo.GetBlob(v.Readme.ID)
		if err != nil {
			return nil, err
		}
		return blob.DataAsync()
	}
	local := func() (*View, error) {
		view, err := gitRepo.GetView(ctx, commitID, treePath, full)
		if err != nil {
			return nil, err
		}
		v := &View{View: view, Readme: view.Readme(lang)}
		if v.Readme != nil {
			v.open = func() (io.ReadCloser, error) { return readmeBlob(v) }
		}
		return v, nil
	}
	if !gitpod.Routed(repo.StorageShare) {
		return local()
	}
	readme := func(v *View, body io.ReadCloser) {
		v.body = &resumedReader{ctx: ctx, r: body, name: "the README of " + repo.FullName(), local: func() (io.ReadCloser, error) { return readmeBlob(v) }}
	}

	key := fmt.Sprintf("view:%d:%s:%x", repo.ID, commitID, sha256.Sum256([]byte(treePath)))
	conn := cache.GetCache()
	if conn != nil {
		if cached, ok := conn.Get(key).(string); ok {
			if view, err := git.DecodeView(gitRepo, []byte(cached)); err == nil {
				v := &View{View: view, Readme: view.Readme(lang)}
				if v.Readme != nil {
					v.open = func() (io.ReadCloser, error) {
						readme(v, runFileOp(ctx, repo, gitRepo, gitpod.Op{Name: gitpod.OpBlob, Commit: v.Readme.ID}))
						return v.body, nil
					}
				}
				return v, nil
			}
		}
	}

	body := runFileOp(ctx, repo, gitRepo, gitpod.Op{Name: gitpod.OpView, Commit: commitID, Path: treePath, Lang: lang, Full: full})
	view, encoded, err := git.ReadView(gitRepo, body.r)
	if err != nil {
		_ = body.Close()
		if git.IsErrNotExist(err) || ctx.Err() != nil {
			return nil, err
		}
		log.Error("The view of %s in %-v is read here, its Git pod failed: %v", treePath, repo, err)
		return local()
	}
	v := &View{View: view, Readme: view.Readme(lang)}
	if v.Readme != nil {
		readme(v, body)
	} else {
		_ = body.Close()
	}
	if conn != nil && view.Kind == git.ViewTree && view.Complete && len(encoded) <= maxCachedView && setting.CacheService.LastCommit.TTL > 0 {
		if err := conn.Put(key, string(encoded), int64(min(viewCacheTTL, setting.CacheService.LastCommit.TTL).Seconds())); err != nil {
			log.Error("Unable to cache the view of a folder of %-v: %v", repo, err)
		}
	}
	return v, nil
}

// resumedReader reads the output of a Git pod and, when that breaks off, the rest from the main instance's own
// repository: the same bytes, since both read one blob.
type resumedReader struct {
	ctx   context.Context
	r     io.ReadCloser
	n     int64
	name  string
	local func() (io.ReadCloser, error) // nil once used
}

func (r *resumedReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	if err == nil || err == io.EOF || r.local == nil || r.ctx.Err() != nil {
		return n, err
	}
	log.Error("The rest of %s is read here, its Git pod failed: %v", r.name, err)
	_ = r.r.Close()
	local, openErr := r.local()
	r.local = nil
	if openErr != nil {
		r.r = io.NopCloser(bytes.NewReader(nil))
		return n, openErr
	}
	r.r = local
	if _, err := io.CopyN(io.Discard, local, r.n); err != nil {
		return n, err
	}
	return n, nil
}

func (r *resumedReader) Close() error { return r.r.Close() }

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

// runFileOp runs op in the Git pod of repo, or here when no pod does, and returns its output.
func runFileOp(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, op gitpod.Op) *fileOp {
	ctx, cancel := context.WithCancel(ctx)
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = w.CloseWithError(gitpod.RunOp(ctx, repo.StorageShare, repo.StorageFolder, false, op, false, w, func() error {
			switch op.Name {
			case gitpod.OpBlob:
				return gitRepo.WriteBlob(op.Commit, w)
			case gitpod.OpView:
				return gitRepo.WriteView(ctx, op.Commit, op.Path, op.Lang, op.Full, w)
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
