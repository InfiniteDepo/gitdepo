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
	"strings"
	"time"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/gitrepo"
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

// localRepo returns gitRepo, the repository the caller has open. A caller without one passes nil: the repository is
// then opened for this read, and done closes it.
func localRepo(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository) (_ *git.Repository, done func(), err error) {
	if gitRepo != nil {
		return gitRepo, func() {}, nil
	}
	gitRepo, err = gitrepo.OpenRepository(ctx, repo)
	if err != nil {
		return nil, nil, err
	}
	return gitRepo, func() { _ = gitRepo.Close() }, nil
}

// localBlob returns the content of a blob read here; closing it ends the use of a repository opened for it.
func localBlob(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, id string) (io.ReadCloser, error) {
	from, done, err := localRepo(ctx, repo, gitRepo)
	if err != nil {
		return nil, err
	}
	blob, err := from.GetBlob(id)
	if err != nil {
		done()
		return nil, err
	}
	content, err := blob.DataAsync()
	if err != nil {
		done()
		return nil, err
	}
	return &closing{ReadCloser: content, done: done}, nil
}

type closing struct {
	io.ReadCloser
	done func()
}

func (c *closing) Close() error {
	err := c.ReadCloser.Close()
	c.done()
	return err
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
		from, done, err := localRepo(ctx, repo, gitRepo)
		if err != nil {
			return nil, err
		}
		defer done()
		info, blob, err := from.GetFile(commitID, treePath, false)
		if err != nil {
			return nil, err
		}
		if gitRepo == nil {
			return &File{FileInfo: *info, Name: blob.Name(), open: func() (io.ReadCloser, error) { return localBlob(ctx, repo, nil, info.ID) }}, nil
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

// OpenBlob returns the blob whose ID is id as a file called name, git.ErrNotExist when the repository has no such
// blob. The caller has checked permissions. For a repository on a routed share its Git pod reads it with one
// operation; one that fails before the blob's size came makes the main instance read it.
func OpenBlob(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, id, name string) (*File, error) {
	op := gitpod.Op{Name: gitpod.OpBlob, Commit: id, Detail: true}
	for inPod := true; ; inPod = false {
		body := startFileOp(ctx, repo, gitRepo, op, inPod)
		f := &File{Name: name, body: body}
		_, err := fmt.Fscanf(body.r, "%s %d\n", &f.ID, &f.Size)
		if err == nil {
			return f, nil
		}
		_ = body.Close()
		if git.IsErrNotExist(err) || !inPod || ctx.Err() != nil || !gitpod.Routed(repo.StorageShare) || !op.Valid() {
			return nil, err
		}
		log.Error("The blob %s of %-v is read here, its Git pod failed: %v", id, repo, err)
	}
}

// maxCachedPreview is the size up to which the file of a preview is kept in the cache, with its content.
const maxCachedPreview = 32 << 10

// previewNotFound is what the cache holds, for a minute, for a preview of a path its commit doesn't have.
const previewNotFound = "-"

// OpenPreview returns the file at treePath in the commit commitID for a preview of some of its lines in a rendered
// text, with the language to highlight it in: see git.Repository.GetFile. It is git.ErrNotExist when there is none or it
// is a directory or a submodule. The page that renders a file on its own (/render/) reads it the same way. The caller
// has checked that the reader may read the code of repo; gitRepo is nil when the caller has it not open. For a repository on a routed share its Git pod reads the file with one operation, and a small file is kept in
// the cache for the next reader, unless the link has an abbreviated commit ID, which can come to name another commit; a
// pod that fails makes the main instance read the file. That a commit has no such file is kept for a minute.
func OpenPreview(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID, treePath string) (*File, error) {
	op := gitpod.Op{Name: gitpod.OpFile, Commit: commitID, Path: treePath, Detail: true}
	f := &File{Name: path.Base(treePath)}
	routed := gitpod.Routed(repo.StorageShare) && op.Valid()
	key := fmt.Sprintf("preview:%d:%s:%x", repo.ID, commitID, sha256.Sum256([]byte(treePath)))
	ttl := int64(min(viewCacheTTL, setting.CacheService.LastCommit.TTL).Seconds())
	conn := cache.GetCache()
	if !routed || ttl <= 0 || len(commitID) != 40 && len(commitID) != 64 {
		conn = nil
	}
	if conn != nil {
		if cached, ok := conn.Get(key).(string); ok {
			if cached == previewNotFound {
				return nil, git.ErrNotExist{RelPath: treePath}
			}
			if line, content, found := strings.Cut(cached, "\n"); found && json.Unmarshal([]byte(line), &f.FileInfo) == nil && int64(len(content)) == f.Size {
				f.body = io.NopCloser(strings.NewReader(content))
				return f, nil
			}
		}
	}

	var body *fileOp
	var line string
	var err error
	for _, inPod := range []bool{true, false} {
		body = startFileOp(ctx, repo, gitRepo, op, inPod)
		if line, err = body.r.ReadString('\n'); err == nil {
			err = json.Unmarshal([]byte(line), &f.FileInfo)
		} else if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		if err == nil || git.IsErrNotExist(err) || !inPod || !routed || ctx.Err() != nil {
			break
		}
		_ = body.Close()
		log.Error("The preview of %s in %-v is read here, its Git pod failed: %v", treePath, repo, err)
	}
	if err != nil {
		_ = body.Close()
		if conn != nil && git.IsErrNotExist(err) {
			// a dead link in a text is asked for on every view of it
			if err := conn.Put(key, previewNotFound, 60); err != nil {
				log.Error("Unable to cache the preview of a file of %-v: %v", repo, err)
			}
		}
		return nil, err
	}
	f.body = &resumedReader{ctx: ctx, r: body, name: treePath + " of " + repo.FullName(), local: func() (io.ReadCloser, error) {
		return localBlob(ctx, repo, gitRepo, f.ID)
	}}
	if conn != nil && f.Size <= maxCachedPreview {
		content, err := io.ReadAll(f.body)
		_ = f.body.Close()
		if err != nil {
			return nil, err
		}
		f.body = io.NopCloser(bytes.NewReader(content))
		if int64(len(content)) == f.Size {
			if err := conn.Put(key, line+string(content), ttl); err != nil {
				log.Error("Unable to cache the preview of a file of %-v: %v", repo, err)
			}
		}
	}
	return f, nil
}

// View is what a page of the code shows of a path in a commit for a reader, with the content of the file or of a
// folder's README once Content is called. Close ends its use.
type View struct {
	*git.View
	Readme *git.ViewReadme // of a folder, nil when it has none

	contentID string // of the blob of the file or of the README, "" without one
	open      func() (io.ReadCloser, error)
	body      io.ReadCloser
}

// HasContent reports whether the view is of a file, or of a folder with a README.
func (v *View) HasContent() bool { return v.contentID != "" }

// Content returns the content of the file, or of the README of a folder that has one. It can be read once and is
// closed by Close.
func (v *View) Content() (io.ReadCloser, error) {
	if v.body == nil {
		body, err := v.open()
		if err != nil {
			return nil, err
		}
		v.body = body
	}
	return v.body, nil
}

// Close ends the read of the content, also of one that wasn't read to its end or at all.
func (v *View) Close() {
	if v.body != nil {
		_ = v.body.Close()
	}
}

// A view is kept in the cache up to maxCachedView, for at most viewCacheTTL: any commit and path a reader opens is a
// view of its own, so what readers can make the cache hold is what they open in that time.
const (
	maxCachedView = 256 << 10
	viewCacheTTL  = time.Hour
)

// OpenView returns the view of treePath ("" for the root) in the commit commitID (a full ID), git.ErrNotExist when
// the commit has no such path; see git.Repository.GetView. The caller has checked permissions. For a repository on a
// routed share its Git pod reads it with one operation. A complete view (not the content of the file or README) is
// kept in the cache, for readers of every language, so the next request for it only asks the pod for that content. A
// pod that fails midway makes the main instance read the rest, or all of it, itself.
func OpenView(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID, treePath, lang string, full bool) (*View, error) {
	return openView(ctx, repo, gitRepo, commitID, treePath, lang, full, false, false, false)
}

// OpenCountedView is OpenView of the root for a page that shows the number of commits and has no repository to count
// them in: a Git pod that reads the view counts them with it (View.Commits). It is 0 when the main instance read the
// view itself, which can then count as well.
func OpenCountedView(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID, lang string) (*View, error) {
	return openView(ctx, repo, gitRepo, commitID, "", lang, false, false, false, true)
}

// OpenLightView is OpenView for a light view (see git.Repository.GetView): a folder's entries and README without the
// last commit of any entry, which costs the same whatever the length of the history.
func OpenLightView(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID, treePath, lang string) (*View, error) {
	return openView(ctx, repo, gitRepo, commitID, treePath, lang, false, false, true, false)
}

// openDetailedView is OpenView for a detailed view (see git.Repository.GetView), which is what the API shows of a path.
func openDetailedView(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID, treePath string) (*View, error) {
	return openView(ctx, repo, gitRepo, commitID, treePath, "", true, true, false, false)
}

func openView(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID, treePath, lang string, full, detailed, light, count bool) (*View, error) {
	if !gitpod.ValidLanguage(lang) {
		lang = ""
	}
	blob := func(v *View) (io.ReadCloser, error) { return localBlob(ctx, repo, gitRepo, v.contentID) }
	newView := func(view *git.View) *View {
		return &View{View: view, Readme: view.Readme(lang), contentID: view.ContentID(lang)}
	}
	local := func() (*View, error) {
		from, done, err := localRepo(ctx, repo, gitRepo)
		if err != nil {
			return nil, err
		}
		defer done()
		view, err := from.GetView(ctx, commitID, treePath, full, detailed, light)
		if err != nil {
			return nil, err
		}
		v := newView(view)
		v.open = func() (io.ReadCloser, error) { return blob(v) }
		return v, nil
	}
	if !gitpod.Routed(repo.StorageShare) {
		return local()
	}
	resumed := func(v *View, body io.ReadCloser) io.ReadCloser {
		return &resumedReader{ctx: ctx, r: body, name: treePath + " of " + repo.FullName(), local: func() (io.ReadCloser, error) { return blob(v) }}
	}

	key := fmt.Sprintf("view:%d:%s:%x", repo.ID, commitID, sha256.Sum256([]byte(treePath)))
	if detailed {
		key = "detailed_" + key
	} else if light {
		key = "light_" + key
	}
	// an answer without what this reader is about to use is one it can't use
	usable := func(view *git.View) bool { return !detailed || view.Self != nil }
	conn := cache.GetCache()
	if conn != nil {
		if cached, ok := conn.Get(key).(string); ok {
			// a view kept without the number of commits this reader asks for is read again, with it
			if view, err := git.DecodeView(gitRepo, []byte(cached)); err == nil && usable(view) && (!count || view.Commits > 0) {
				v := newView(view)
				v.open = func() (io.ReadCloser, error) {
					return resumed(v, runFileOp(ctx, repo, gitRepo, gitpod.Op{Name: gitpod.OpBlob, Commit: v.contentID})), nil
				}
				return v, nil
			}
		}
	}

	body := runFileOp(ctx, repo, gitRepo, gitpod.Op{Name: gitpod.OpView, Commit: commitID, Path: treePath, Lang: lang, Full: full, Detail: detailed, Light: light, Count: count})
	view, encoded, err := git.ReadView(gitRepo, body.r)
	if err == nil && !usable(view) {
		err = errors.New("a view without the details asked for")
	}
	if err != nil {
		_ = body.Close()
		if git.IsErrNotExist(err) {
			return nil, git.ErrNotExist{RelPath: treePath} // as the main instance's own read says it
		}
		if ctx.Err() != nil {
			return nil, err
		}
		log.Error("The view of %s in %-v is read here, its Git pod failed: %v", treePath, repo, err)
		return local()
	}
	v := newView(view)
	if v.HasContent() {
		v.body = resumed(v, body)
	} else {
		_ = body.Close()
	}
	if conn != nil && (view.Complete || light) && len(encoded) <= maxCachedView && setting.CacheService.LastCommit.TTL > 0 {
		if err := conn.Put(key, string(encoded), int64(min(viewCacheTTL, setting.CacheService.LastCommit.TTL).Seconds())); err != nil {
			log.Error("Unable to cache the view of a path of %-v: %v", repo, err)
		}
	}
	return v, nil
}

// OpenTree returns limit entries, after the first skip, of the folder treePath ("" for the root) in the commit commitID
// (a full ID), with those of its folders when recursive, only the paths of the files below it when filesOnly and
// folders first when dirsFirst; see
// git.Repository.GetTreeList. For a path that isn't a folder it returns only the Entry, and the content of a file or
// a symbolic link, which the caller closes. It is git.ErrNotExist when the commit has no such path. The caller has
// checked permissions. For a repository on a routed share its Git pod reads it with one operation; a pod that fails
// midway makes the main instance read the rest, or all of it, itself.
func OpenTree(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID, treePath string, recursive, filesOnly, dirsFirst bool, skip, limit int) (*git.TreeList, io.ReadCloser, error) {
	op := gitpod.Op{Name: gitpod.OpTree, Commit: commitID, Path: treePath, Full: recursive, Files: filesOnly, Sorted: dirsFirst, Skip: skip, Limit: limit}
	body := runFileOp(ctx, repo, gitRepo, op)
	list, err := git.ReadTreeList(body.r)
	if err != nil && !git.IsErrNotExist(err) && ctx.Err() == nil && gitpod.Routed(repo.StorageShare) && op.Valid() {
		log.Error("The tree of %s in %-v is read here, its Git pod failed: %v", treePath, repo, err)
		_ = body.Close()
		body = startFileOp(ctx, repo, gitRepo, op, false)
		list, err = git.ReadTreeList(body.r)
	}
	if err != nil || list.Entry == nil || list.Entry.Mode == git.EntryModeCommit {
		_ = body.Close()
		return list, nil, err
	}
	return list, &resumedReader{ctx: ctx, r: body, name: treePath + " of " + repo.FullName(), local: func() (io.ReadCloser, error) {
		return localBlob(ctx, repo, gitRepo, list.Entry.ID)
	}}, nil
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
	return startFileOp(ctx, repo, gitRepo, op, true)
}

// readOp returns what read makes of the output of op, which it must read to its end. When the repository's Git pod
// fails on the way, the main instance runs the operation itself.
func readOp[T any](ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, op gitpod.Op, read func(io.Reader) (T, error)) (T, error) {
	body := runFileOp(ctx, repo, gitRepo, op)
	v, err := read(body.r)
	_ = body.Close()
	if err == nil || git.IsErrNotExist(err) || ctx.Err() != nil || !gitpod.Routed(repo.StorageShare) || !op.Valid() { // an operation that isn't valid ran here
		return v, err
	}
	log.Error("The operation %s on %-v runs here, its Git pod failed: %v", op.Name, repo, err)
	body = startFileOp(ctx, repo, gitRepo, op, false)
	defer body.Close()
	return read(body.r)
}

// startFileOp is runFileOp, which never asks a Git pod unless inPod.
func startFileOp(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, op gitpod.Op, inPod bool) *fileOp {
	ctx, cancel := context.WithCancel(ctx)
	r, w := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { // no handler's recover reaches this goroutine
			if p := recover(); p != nil {
				log.Error("Operation %s of repository %d: panic: %v\n%s", op.Name, repo.ID, p, log.Stack(2))
				_ = w.CloseWithError(fmt.Errorf("operation %s: panic: %v", op.Name, p))
			}
		}()
		share := repo.StorageShare
		if !inPod {
			share = "" // no share without a name is routed
		}
		_ = w.CloseWithError(gitpod.RunOp(ctx, share, repo.StorageFolder, false, op, false, w, func() error {
			gitRepo, done, err := localRepo(ctx, repo, gitRepo)
			if err != nil {
				return err
			}
			defer done()
			switch op.Name {
			case gitpod.OpBlob:
				if op.Detail {
					return gitRepo.WriteSizedBlob(op.Commit, w)
				}
				return gitRepo.WriteBlob(op.Commit, w)
			case gitpod.OpView:
				return gitRepo.WriteView(ctx, op.Commit, op.Path, op.Lang, op.Full, op.Detail, op.Light, op.Count, w)
			case gitpod.OpTree:
				return gitRepo.WriteTreeList(op.Commit, op.Path, op.Full, op.Files, op.Sorted, op.Skip, op.Limit, w)
			case gitpod.OpObjects:
				return gitRepo.WriteObjects(op.Paths, w)
			case gitpod.OpLockables:
				return gitRepo.WriteLockables(op.Commit, op.Paths, w)
			case gitpod.OpBlame:
				return gitRepo.WriteBlame(ctx, op.Commit, op.Path, op.BlameOptions(), w)
			case gitpod.OpCommits:
				return gitRepo.WriteCommitList(ctx, op.CommitListOptions(), w)
			}
			return gitRepo.WriteFile(op.Commit, op.Path, op.Detail, w)
		}))
	}()
	return &fileOp{r: bufio.NewReader(r), stop: func() {
		cancel()
		_ = r.Close()
		<-done
	}}
}
