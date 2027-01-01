// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"bufio"
	"encoding/gob"
	"errors"
	"io"
	"iter"
	"path"
	"slices"
	"strings"
)

// PathQuery asks what a commit has of some paths: of each group, the first path it has.
type PathQuery struct {
	Groups [][]string
	Fold   int      // in the first Fold groups the last name of a path matches in any case, as GetTreeEntryByFoldedPath
	Exts   []string // after a folder come the entries in it whose names end in one of these
	// Limit is the size up to which a file comes with its content, and once the contents before it are as much
	// together, no later file does: the reader asks for the ones it needs by their ID. 0 is any size.
	Limit int64
}

// PathFound is a path of a PathQuery that the commit has.
type PathFound struct {
	Group      int    // of the query
	Path       string // as the commit has it
	Mode       EntryMode
	ID         string
	Size       int64 // of a file or a symbolic link
	InFolder   bool  // an entry of the folder found before it
	HasContent bool
	Content    []byte // of a file or a symbolic link, when HasContent

}

// IsFile reports whether the path is a file or a symbolic link, which has a content.
func (f *PathFound) IsFile() bool { return f.Mode != EntryModeTree && f.Mode != EntryModeCommit }

// WritePaths writes what the commit commitID has of q to w, for ReadPaths, leaving out the first skip paths found:
// each with its content after it, a file of a folder like any other. It is ErrNotExist without such a commit. A
// path that can't be looked up counts as one the commit lacks, as for the readers this replaces.
func (repo *Repository) WritePaths(commitID string, q PathQuery, skip int, w io.Writer) error {
	commit, err := repo.GetCommit(commitID)
	if err != nil {
		return err
	}
	enc := gob.NewEncoder(w)
	var sent int64
	send := func(f PathFound, e *TreeEntry) error {
		f.Mode, f.ID = e.Mode(), e.ID.String()
		if !e.IsDir() && !e.IsSubmodule() {
			f.Size = e.Size()
			if f.HasContent = q.Limit == 0 || f.Size <= q.Limit && sent < q.Limit; f.HasContent {
				sent += f.Size
			}
		}
		if skip > 0 {
			skip--
			return nil
		}
		if err := enc.Encode(f); err != nil || !f.HasContent {
			return err
		}
		return e.Blob().writeTo(w)
	}
	for g, group := range q.Groups {
		for _, p := range group {
			lookup := commit.GetTreeEntryByPath
			if g < q.Fold {
				lookup = commit.GetTreeEntryByFoldedPath
			}
			e, err := lookup(p)
			if err != nil {
				continue
			}
			found := path.Join(path.Dir(p), e.Name())
			if err := send(PathFound{Group: g, Path: found}, e); err != nil {
				return err
			}
			if e.IsDir() && len(q.Exts) > 0 {
				tree, err := commit.SubTree(found)
				if err != nil {
					return err
				}
				entries, err := tree.ListEntries()
				if err != nil {
					return err
				}
				for _, in := range entries {
					if !slices.ContainsFunc(q.Exts, func(ext string) bool { return strings.HasSuffix(in.Name(), ext) }) {
						continue
					}
					if err := send(PathFound{Group: g, Path: path.Join(found, in.Name()), InFolder: true}, in); err != nil {
						return err
					}
				}
			}
			break
		}
	}
	return enc.Encode(PathFound{Group: -1}) // the end: an output cut off before it is never taken for a whole one
}

// ReadPaths reads what WritePaths wrote, one path at a time, and stops with the error of an output that isn't whole.
func ReadPaths(r *bufio.Reader) iter.Seq2[*PathFound, error] {
	return func(yield func(*PathFound, error) bool) {
		dec := gob.NewDecoder(r)
		for {
			f := &PathFound{}
			err := dec.Decode(f)
			if err == nil && f.Group < 0 {
				return
			}
			if err == nil && f.HasContent {
				if f.Content, err = io.ReadAll(io.LimitReader(r, f.Size)); err == nil && int64(len(f.Content)) != f.Size {
					err = io.ErrUnexpectedEOF
				}
			}
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			if err != nil {
				yield(nil, err)
				return
			}
			if !yield(f, nil) {
				return
			}
		}
	}
}
