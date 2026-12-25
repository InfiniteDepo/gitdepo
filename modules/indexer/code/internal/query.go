// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package internal

// SearchReport is what a search tells besides its results.
type SearchReport struct {
	// Ignored lists the parts of the query the indexer can't search (such as "file:" or "NOT"), which the search
	// left out.
	Ignored []string
	// Repos counts the matching files per repository, of the indexers that count them (zoekt), in the same window
	// as the language counts.
	Repos []*SearchResultRepo
	// Partial is true when the language and repository counts cover only the best MaxSearchWindow files of more
	// matching files (zoekt); bleve and Elasticsearch count every match.
	Partial bool
}

// SearchResultRepo is the number of matching files of a repository.
type SearchResultRepo struct {
	RepoID int64
	Count  int
}
