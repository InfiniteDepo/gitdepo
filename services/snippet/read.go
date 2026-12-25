// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package snippet

import (
	"context"
	"io"
	"regexp"

	snippet_model "forgejo.org/models/snippet"
	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
)

// revisionPattern is what a revision in a URL may be: a full or abbreviated commit ID.
var revisionPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// ViewFile is a file of a snippet at a revision. Content is empty when the file is larger than [ui]
// MAX_DISPLAY_FILE_SIZE (TooLarge).
type ViewFile struct {
	Name     string
	Size     int64
	Content  []byte
	TooLarge bool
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
// commit on its branch, or an unknown revision, is git.ErrNotExist.
func OpenRevision(ctx context.Context, s *snippet_model.Snippet, rev string) (*Revision, error) {
	if rev != "" && !revisionPattern.MatchString(rev) {
		return nil, git.ErrNotExist{ID: rev}
	}
	gitRepo, err := git.OpenRepository(ctx, s.RepoPath())
	if err != nil {
		return nil, err
	}
	if rev == "" {
		if rev, err = gitRepo.GetRefCommitID(branchRef); err != nil {
			gitRepo.Close()
			return nil, git.ErrNotExist{ID: Branch}
		}
	}
	commit, err := gitRepo.GetCommit(rev)
	if err != nil {
		gitRepo.Close()
		return nil, err
	}
	return &Revision{Repo: gitRepo, Commit: commit}, nil
}

// Files returns the files at the top of the revision's tree, with their content when it is small enough to show.
func (r *Revision) Files() ([]*ViewFile, error) {
	entries, err := r.Commit.ListEntries()
	if err != nil {
		return nil, err
	}
	files := make([]*ViewFile, 0, len(entries))
	for _, e := range entries {
		if !e.IsRegular() && !e.IsExecutable() {
			continue
		}
		f := &ViewFile{Name: e.Name(), Size: e.Size()}
		if f.Size > setting.UI.MaxDisplayFileSize {
			f.TooLarge = true
		} else if f.Content, err = readBlob(e.Blob(), f.Size); err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

// Blob returns the file name of the revision's top tree, or nil when there is none.
func (r *Revision) Blob(name string) *git.Blob {
	e, err := r.Commit.GetTreeEntryByPath(name)
	if err != nil || (!e.IsRegular() && !e.IsExecutable()) || !ValidName(name) {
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
	return io.ReadAll(rc)
}

// History returns a page of the revisions up to the revision's commit, newest first.
func (r *Revision) History(page, pageSize int) ([]*git.Commit, error) {
	return r.Commit.CommitsByRange(page, pageSize, "")
}

// Diff returns the patch of the revision against its first parent (the whole content for the first revision), at
// most maxDiff bytes, and whether it was cut.
func (r *Revision) Diff(ctx context.Context) ([]byte, bool, error) {
	w := &limitedWriter{max: maxDiff}
	err := git.NewCommand(ctx, "show", "--no-color", "--format=", "--patch", "--first-parent").AddDynamicArguments(r.Commit.ID.String()).
		Run(&git.RunOpts{Dir: r.Repo.Path, Stdout: w})
	return w.buf, w.cut, err
}

type limitedWriter struct {
	buf []byte
	max int
	cut bool
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if room := w.max - len(w.buf); len(p) > room {
		w.buf, w.cut = append(w.buf, p[:max(room, 0)]...), true
	} else {
		w.buf = append(w.buf, p...)
	}
	return len(p), nil
}
