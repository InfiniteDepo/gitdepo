// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package snippet

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	snippet_model "forgejo.org/models/snippet"
	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
)

// revisionPattern is what a revision in a URL may be: a full or abbreviated commit ID.
var revisionPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// ViewFile is a file of a snippet at a revision. Content is empty when the file is larger than [ui]
// MAX_DISPLAY_FILE_SIZE or than what is left of the page's budget (TooLarge).
type ViewFile struct {
	Name     string
	Size     int64
	Content  []byte
	TooLarge bool
	Binary   bool // not UTF-8 text
}

// Revision is a snippet's repository opened at a commit. Close it.
type Revision struct {
	Repo   *git.Repository
	Commit *git.Commit
}

func (r *Revision) Close() {
	r.Repo.Close()
}

// OpenRevision opens the snippet at rev (a commit ID), or at its branch when rev is empty. A snippet without a
// commit on its branch, or an unknown or ambiguous revision, is git.ErrNotExist.
func OpenRevision(ctx context.Context, s *snippet_model.Snippet, rev string) (*Revision, error) {
	if rev != "" && !revisionPattern.MatchString(rev) {
		return nil, git.ErrNotExist{ID: rev}
	}
	ref := rev
	if ref == "" {
		ref = branchRef
	}
	id, _, runErr := git.NewCommand(ctx, "rev-parse", "--verify", "--quiet").AddDynamicArguments(ref + "^{commit}").
		RunStdString(&git.RunOpts{Dir: s.RepoPath()})
	if runErr != nil {
		return nil, git.ErrNotExist{ID: ref}
	}
	gitRepo, err := git.OpenRepository(ctx, s.RepoPath())
	if err != nil {
		return nil, err
	}
	commit, err := gitRepo.GetCommit(strings.TrimSpace(id))
	if err != nil {
		gitRepo.Close()
		return nil, err
	}
	return &Revision{Repo: gitRepo, Commit: commit}, nil
}

// Files returns the files at the top of the revision's tree, at most [snippets] MAX_FILES of them (hidden counts
// the others), with their content while it fits the page's budget of [snippets] MAX_SIZE bytes.
func (r *Revision) Files() (files []*ViewFile, hidden int, err error) {
	entries, err := r.Commit.ListEntries()
	if err != nil {
		return nil, 0, err
	}
	budget := setting.Snippets.MaxSize
	for _, e := range entries {
		if !e.IsRegular() && !e.IsExecutable() {
			continue
		}
		if len(files) == setting.Snippets.MaxFiles {
			hidden++
			continue
		}
		f := &ViewFile{Name: e.Name(), Size: e.Size()}
		if f.Size > setting.UI.MaxDisplayFileSize || f.Size > budget {
			f.TooLarge = true
		} else {
			if f.Content, err = readBlob(e.Blob(), f.Size); err != nil {
				return nil, 0, err
			}
			budget -= f.Size
			f.Binary = !utf8.Valid(f.Content) || bytes.IndexByte(f.Content, 0) >= 0
		}
		files = append(files, f)
	}
	return files, hidden, nil
}

// EditableFiles returns the files the web edits: the regular files at the top of the revision's tree. A revision
// with a file too large to show, a binary one or more files than the page shows is changed only with git.
func (r *Revision) EditableFiles() ([]File, error) {
	files, hidden, err := r.Files()
	if err != nil {
		return nil, err
	}
	if hidden > 0 {
		return nil, ErrInvalid{"snippets.error.edit_unsupported"}
	}
	out := make([]File, 0, len(files))
	for _, f := range files {
		if f.TooLarge || f.Binary {
			return nil, ErrInvalid{"snippets.error.edit_unsupported"}
		}
		out = append(out, File{Name: f.Name, Content: string(f.Content)})
	}
	return out, nil
}

// Blob returns the file name of the revision's top tree, or nil when there is none.
func (r *Revision) Blob(name string) *git.Blob {
	e, err := r.Commit.GetTreeEntryByPath(name)
	// a file above [snippets] MAX_SIZE can't be pushed; one is never served
	if err != nil || (!e.IsRegular() && !e.IsExecutable()) || !ValidName(name) || e.Size() > setting.Snippets.MaxSize {
		return nil
	}
	return e.Blob()
}

func readBlob(b *git.Blob, size int64) ([]byte, error) {
	rc, _, err := b.NewReader(size)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(io.LimitReader(rc, size))
}

// History returns a page of the revisions up to the revision's commit, newest first.
func (r *Revision) History(page, pageSize int) ([]*git.Commit, error) {
	return r.Commit.CommitsByRange(page, pageSize, "")
}

var errDiffTooLarge = errors.New("diff too large")

// Diff returns the patch of the revision against its first parent (the whole content for the first revision), at
// most maxDiff bytes, and whether it was cut; git is stopped at the limit.
func (r *Revision) Diff(ctx context.Context) ([]byte, bool, error) {
	w := &limitedWriter{max: maxDiff}
	err := git.NewCommand(ctx, "show", "--no-color", "--no-ext-diff", "--no-textconv", "--format=", "--patch", "--first-parent").
		AddDynamicArguments(r.Commit.ID.String()).
		Run(&git.RunOpts{Dir: r.Repo.Path, Stdout: w, Timeout: time.Duration(setting.Git.Timeout.Default) * time.Second})
	if w.cut {
		return w.buf, true, nil
	}
	return w.buf, false, err
}

// limitedWriter keeps the first max bytes and then fails, which stops the command writing to it.
type limitedWriter struct {
	buf []byte
	max int
	cut bool
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if room := w.max - len(w.buf); len(p) > room {
		w.buf, w.cut = append(w.buf, p[:room]...), true
		return room, errDiffTooLarge
	}
	w.buf = append(w.buf, p...)
	return len(p), nil
}
