// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package internal

import (
	"html/template"

	"forgejo.org/modules/timeutil"
)

type FileUpdate struct {
	Filename string
	BlobSha  string
	Size     int64
	Sized    bool
}

// RepoChanges changes (file additions/updates/removals) to a repo
type RepoChanges struct {
	Updates          []FileUpdate
	RemovedFilenames []string
}

// BranchFiles are all indexable files of a branch.
type BranchFiles struct {
	Name     string
	CommitID string
	Files    []FileUpdate
}

// IndexerData represents data stored in the code indexer
type IndexerData struct {
	RepoID int64
	// Reindex drops what is indexed of the repo and indexes it again from scratch, in the same run.
	Reindex bool `json:",omitempty"`
	// Set limits the item to one index set of the search pods (code.SetBlue, code.SetGreen); empty is every set
	// that is indexed into.
	Set string `json:",omitempty"`
}

// Matches found in code with zoekt indexer
type Match struct {
	Start      int
	End        int
	LineNumber int
}

// SearchResult result of performing a search in a repo
type SearchResult struct {
	RepoID      int64
	Branch      string
	StartIndex  int
	EndIndex    int
	Filename    string
	Content     string
	CommitID    string
	UpdatedUnix timeutil.TimeStamp
	Language    string
	Color       string
	Matches     []Match
	LineNumbers []int
	LineOffsets []int
	// Score ranks the result among those of one search; the search pods' results are merged by it.
	Score float64
}

// SearchResultLanguages result of top languages count in search results
type SearchResultLanguages struct {
	Language string
	Color    string
	Count    int
}

type Result struct {
	RepoID      int64
	Branch      string
	Filename    string
	CommitID    string
	UpdatedUnix timeutil.TimeStamp
	Language    string
	Color       string
	Lines       []ResultLine
	// MatchLines are the file line numbers of the matches, in order.
	MatchLines []int
}

type ResultLine struct {
	Num              int
	FormattedContent template.HTML
}

type ResultFormatter interface {
	Format(*SearchResult) (*Result, error)
}
