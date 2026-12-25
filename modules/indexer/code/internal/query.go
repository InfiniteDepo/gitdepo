// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package internal

// SearchReport is what a search tells besides its results.
type SearchReport struct {
	// CountFacets asks for the language and repository counts of a page that shows them (explore, owner and
	// repository pages): zoekt then builds the matches of its whole window, not only of the files up to the page.
	CountFacets bool
	// Ignored lists the parts of the query the indexer can't search (such as "file:" or "NOT"), which the search
	// left out.
	Ignored []string
	// Repos counts the matching files per repository with CountFacets, of the indexers that count them (zoekt), in
	// the same window as the language counts.
	Repos []*SearchResultRepo
	// Partial is true when the counts asked for by CountFacets cover only the first MaxSearchWindow of more matching
	// files (zoekt); bleve and Elasticsearch count every match.
	Partial bool
}

// SearchResultRepo is the number of matching files of a repository.
type SearchResultRepo struct {
	RepoID int64
	Count  int
}
