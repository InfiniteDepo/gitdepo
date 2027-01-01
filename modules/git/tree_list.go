// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"encoding/gob"
	"io"
)

// TreeList is a part of the entries of a tree, in git's order.
type TreeList struct {
	ID      string // of the tree
	Total   int    // how many entries the tree has
	Entries []TreeListEntry
}

// TreeListEntry is an entry of a TreeList.
type TreeListEntry struct {
	Path string // from the tree
	Mode EntryMode
	ID   string
	Size int64 // of a file or a symbolic link
}

// GetTreeList returns limit entries, after the first skip, of the tree with the ID id (of a tree, or of a commit
// for its tree), with those of its folders when recursive. It is ErrNotExist when there is no such tree.
func (repo *Repository) GetTreeList(id string, recursive bool, skip, limit int) (*TreeList, error) {
	tree, err := repo.GetTree(id)
	if err != nil || tree == nil {
		return nil, ErrNotExist{ID: id}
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
	list := &TreeList{ID: tree.ResolvedID.String(), Total: len(entries)}
	start := min(max(skip, 0), len(entries))
	for _, e := range entries[start : start+min(max(limit, 0), len(entries)-start)] {
		list.Entries = append(list.Entries, TreeListEntry{Path: e.Name(), Mode: e.Mode(), ID: e.ID.String(), Size: e.Size()})
	}
	return list, nil
}

// WriteTreeList writes GetTreeList's result to w, for ReadTreeList.
func (repo *Repository) WriteTreeList(id string, recursive bool, skip, limit int, w io.Writer) error {
	list, err := repo.GetTreeList(id, recursive, skip, limit)
	if err != nil {
		return err
	}
	return gob.NewEncoder(w).Encode(list)
}

// ReadTreeList reads what WriteTreeList wrote.
func ReadTreeList(r io.Reader) (*TreeList, error) {
	list := &TreeList{}
	if err := gob.NewDecoder(r).Decode(list); err != nil {
		return nil, err
	}
	return list, nil
}
