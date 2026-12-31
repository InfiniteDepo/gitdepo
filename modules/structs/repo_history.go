// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

// Blame is the blame of a range of lines of a file at one commit
type Blame struct {
	// the commit the file was blamed at
	SHA  string `json:"sha"`
	Path string `json:"path"`
	// number of lines of the whole file
	TotalLines int `json:"total_lines"`
	// first line of this page (1-based)
	From int `json:"from"`
	// last line of this page (inclusive), 0 when the file is empty
	To int `json:"to"`
	// consecutive lines that come from the same commit
	Ranges []*BlameRange `json:"ranges"`
	// the commits the ranges name, in the order they first appear
	Commits []*BlameCommit `json:"commits"`
}

// BlameRange is a run of consecutive lines that come from one commit
type BlameRange struct {
	From  int      `json:"from"`
	To    int      `json:"to"`
	SHA   string   `json:"sha"`
	Lines []string `json:"lines"`
}

// BlameCommit is a commit named by a blame
type BlameCommit struct {
	SHA       string      `json:"sha"`
	Author    *CommitUser `json:"author"`
	Committer *CommitUser `json:"committer"`
	Summary   string      `json:"summary"`
	// path of the file in this commit (differs from the blamed path after a rename)
	Path string `json:"path"`
	// the commit before this one that touched the file, and its path there
	PreviousSHA  string `json:"previous_sha,omitempty"`
	PreviousPath string `json:"previous_path,omitempty"`
	// the commit is the oldest one blame looked at
	Boundary bool `json:"boundary,omitempty"`
}

// CommitAncestry tells whether one commit is an ancestor of another
type CommitAncestry struct {
	Ancestor   string `json:"ancestor"`
	Descendant string `json:"descendant"`
	IsAncestor bool   `json:"is_ancestor"`
}

// MergeBase is the best common ancestor of two commits
type MergeBase struct {
	Base string `json:"base"`
	Head string `json:"head"`
	// empty when the commits share no history
	MergeBase string `json:"merge_base"`
}

// FileContentsBatch is a read of many paths at one commit
type FileContentsBatch struct {
	// the commit every path was read at
	SHA   string              `json:"sha"`
	Files []*FileContentsItem `json:"files"`
}

// FileContentsItem is one path of a FileContentsBatch
type FileContentsItem struct {
	Path string `json:"path"`
	// null when the path is missing or invalid
	Contents *ContentsResponse `json:"contents"`
	// for a directory: its entries
	Entries []*GitEntry `json:"entries,omitempty"`
	// the directory has more entries than were returned
	EntriesTruncated bool `json:"entries_truncated,omitempty"`
	// the file's content was left out because the response reached its size budget; read it on its own
	ContentOmitted bool `json:"content_omitted,omitempty"`
	// "not_found" or "invalid_path"
	Error string `json:"error,omitempty"`
}
