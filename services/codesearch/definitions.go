// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package codesearch

import (
	"context"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/services/authz"
)

// MaxDefinitionFiles caps the files a definition lookup returns.
const MaxDefinitionFiles = 100

// Definition is a definition found by FindDefinitions. It is search-based: the symbols come from the indexed
// files of the default branch (package modules/indexer/code/symbols), so one may be missing, out of date or a
// false match, unlike a precise answer from a code intelligence index.
type Definition struct {
	Repo        *repo_model.Repository
	Filename    string
	CommitID    string
	Language    string
	Line        int
	SearchBased bool
}

// FindDefinitions looks up the definitions named exactly name (case-sensitive) on the indexed default branch: in
// repo, or with repo nil in every repository of ownerID (every owner if 0) whose code doer may read, narrowed by
// reducer as Search does. It goes through Search's readable set and live permission check, so a repository doer
// can't read is never searched nor returned; at most limit files (MaxDefinitionFiles) are returned. The errors are
// those of code_indexer.PerformSearch, e.g. code_indexer.ErrSymbolsNotSupported with an indexer other than zoekt.
func FindDefinitions(ctx context.Context, doer *user_model.User, reducer authz.AuthorizationReducer, ownerID int64, repo *repo_model.Repository, name string, limit int) ([]*Definition, error) {
	var only int64
	if repo != nil {
		ownerID, only = repo.OwnerID, repo.ID
	}
	if limit <= 0 || limit > MaxDefinitionFiles {
		limit = MaxDefinitionFiles
	}
	_, results, _, repos, err := search(ctx, doer, ownerID, reducer, &code_indexer.SearchOptions{
		Keyword:   name,
		Mode:      code_indexer.SearchModeSymbol,
		Paginator: &db.ListOptions{Page: 1, PageSize: limit},
	}, only)
	if err != nil {
		return nil, err
	}
	var defs []*Definition
	for _, r := range results {
		for _, line := range r.MatchLines {
			defs = append(defs, &Definition{
				Repo: repos[r.RepoID], Filename: r.Filename, CommitID: r.CommitID, Language: r.Language, Line: line, SearchBased: true,
			})
		}
	}
	return defs, nil
}
