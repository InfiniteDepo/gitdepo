// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"encoding/gob"
	"io"
	"slices"
)

// TreeList is a part of the entries of a tree, in git's order.
type TreeList struct {
	ID      string // of the tree
	Total   int    // how many entries the tree has
	Entries []TreeListEntry
	Entry   *TreeListEntry // of a path that isn't a folder; then nothing else is set
}

// TreeListEntry is an entry of a TreeList.
type TreeListEntry struct {
	Path string // from the tree
	Mode EntryMode
	ID   string
	Size int64 // of a file or a symbolic link
}

// GetTreeList returns limit entries, after the first skip, of the tree with the ID id (of a tree, or of a commit
// for its tree), with those of its folders when recursive and without the folders themselves when filesOnly. With a
// treePath it is the tree at that path in the commit id, or, when the path isn't a folder, only its Entry. It is
// ErrNotExist when there is no such tree or path.
func (repo *Repository) GetTreeList(id, treePath string, recursive, filesOnly bool, skip, limit int) (*TreeList, error) {
	tree, err := repo.GetTree(id)
	if err != nil || tree == nil {
		return nil, ErrNotExist{ID: id}
	}
	treeID := tree.ResolvedID
	if treePath != "" {
		entry, err := tree.GetTreeEntryByPath(treePath)
		if err != nil {
			return nil, err
		}
		if !entry.IsDir() {
			return &TreeList{Entry: &TreeListEntry{Path: entry.Name(), Mode: entry.Mode(), ID: entry.ID.String(), Size: entry.Size()}}, nil
		}
		if tree, err = tree.SubTree(treePath); err != nil {
			return nil, err
		}
		treeID = tree.ID
	}
	var entries Entries
	if recursive {
		entries, err = tree.ListEntriesRecursiveWithSize()
	} else {
		entries, err = tree.ListEntries()
	}
	if err != nil {
		return nil, err
	}
	if filesOnly {
		entries = slices.DeleteFunc(slices.Clone(entries), func(e *TreeEntry) bool { return e.IsDir() })
	}
	list := &TreeList{ID: treeID.String(), Total: len(entries)}
	start := min(max(skip, 0), len(entries))
	for _, e := range entries[start : start+min(max(limit, 0), len(entries)-start)] {
		list.Entries = append(list.Entries, TreeListEntry{Path: e.Name(), Mode: e.Mode(), ID: e.ID.String(), Size: e.Size()})
	}
	return list, nil
}

// WriteTreeList writes GetTreeList's result to w, for ReadTreeList, and after it the content of an Entry that is a
// file or a symbolic link.
func (repo *Repository) WriteTreeList(id, treePath string, recursive, filesOnly bool, skip, limit int, w io.Writer) error {
	list, err := repo.GetTreeList(id, treePath, recursive, filesOnly, skip, limit)
	if err != nil {
		return err
	}
	if err := gob.NewEncoder(w).Encode(list); err != nil {
		return err
	}
	if list.Entry != nil && list.Entry.Mode != EntryModeCommit {
		return repo.WriteBlob(list.Entry.ID, w)
	}
	return nil
}

// ReadTreeList reads what WriteTreeList wrote, and no more of r when it reads byte by byte (a bufio.Reader).
func ReadTreeList(r io.Reader) (*TreeList, error) {
	list := &TreeList{}
	if err := gob.NewDecoder(r).Decode(list); err != nil {
		return nil, err
	}
	return list, nil
}
