// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package codesearch runs code searches across repositories for a user: the engine searches only the repositories
// the user may read the code of, so ranking, limits, totals and language counts never see another one, and every
// result is checked again against the live permission before it is shown.
package codesearch

import (
	"context"
	"time"

	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	code_indexer "forgejo.org/modules/indexer/code"

	"github.com/hashicorp/golang-lru/v2/expirable"
	"xorm.io/builder"
)

// readableTTL is how long a user's readable set is reused: a permission lost meanwhile still hides the
// repository's results (live check), but its matches may count in the totals until the entry expires.
const readableTTL = 30 * time.Second

type readableKey struct {
	doerID, ownerID   int64
	admin, restricted bool
}

// maxCachedIDs bounds one cached set: a larger one (a site admin's on a big instance) is computed per search, so the
// cache holds at most 128 × maxCachedIDs IDs.
const maxCachedIDs = 10000

var readableCache = expirable.NewLRU[readableKey, []int64](128, nil, readableTTL)

// ReadableRepoIDs returns the repositories (of ownerID, every owner if 0) whose code doer (nil: anonymous) may read:
// not trashed, with a Code unit the site and the organization allow, readable as GetUserRepoPermission decides.
func ReadableRepoIDs(ctx context.Context, doer *user_model.User, ownerID int64) ([]int64, error) {
	key := readableKey{ownerID: ownerID}
	if doer != nil {
		key.doerID, key.admin, key.restricted = doer.ID, doer.IsAdmin, doer.IsRestricted
	}
	if ids, ok := readableCache.Get(key); ok {
		return ids, nil
	}
	var cond builder.Cond
	switch {
	case doer == nil || doer.ID > 0:
		cond = repo_model.OrgUnitRepoCond(ctx, ownerID, doer, key.admin, unit.TypeCode)
	case doer.IsAccessTokenBot():
		// a token identity reads only the repositories its token covers, never public ones (GetUserRepoPermission)
		cond = repo_model.OrgUnitRepoCond(ctx, ownerID, nil, true, unit.TypeCode).And(doer.BotToken.CoversRepoCond())
	default:
		return nil, nil // the Actions user and other system identities read through their task, never by user
	}
	ids, err := repo_model.SearchRepositoryIDsByCondition(ctx, cond)
	if err != nil {
		return nil, err
	}
	if len(ids) <= maxCachedIDs {
		readableCache.Add(key, ids)
	}
	return ids, nil
}

func forgetReadable(doer *user_model.User, ownerID int64) {
	key := readableKey{ownerID: ownerID}
	if doer != nil {
		key.doerID, key.admin, key.restricted = doer.ID, doer.IsAdmin, doer.IsRestricted
	}
	readableCache.Remove(key)
}

// Search searches the code of the repositories of ownerID (every owner if 0) that doer may read; opts.RepoIDs is
// set here. The returned map holds the repository of every result.
func Search(ctx context.Context, doer *user_model.User, ownerID int64, opts *code_indexer.SearchOptions) (int, code_indexer.Results, []*code_indexer.SearchResultLanguages, map[int64]*repo_model.Repository, error) {
	for retry := true; ; retry = false {
		ids, err := ReadableRepoIDs(ctx, doer, ownerID)
		if err != nil {
			return 0, nil, nil, nil, err
		}
		opts.RepoIDs = ids
		total, results, langs, err := code_indexer.PerformSearch(ctx, opts)
		if err != nil {
			return 0, nil, nil, nil, err
		}
		repos, dropped, err := liveReadable(ctx, doer, results.RepoIDs())
		if err != nil {
			return 0, nil, nil, nil, err
		}
		if dropped && retry {
			// the cached set is stale: search again with a fresh one, so the totals don't count the repository
			forgetReadable(doer, ownerID)
			continue
		}
		kept := results[:0]
		for _, r := range results {
			if repos[r.RepoID] != nil {
				kept = append(kept, r)
			}
		}
		return total, kept, langs, repos, nil
	}
}

// liveReadable loads the repositories and keeps those whose code doer may read now; dropped tells if any wasn't.
func liveReadable(ctx context.Context, doer *user_model.User, ids []int64) (map[int64]*repo_model.Repository, bool, error) {
	repos, err := repo_model.GetRepositoriesMapByIDs(ctx, ids)
	if err != nil {
		return nil, false, err
	}
	dropped := len(repos) != len(ids)
	for id, repo := range repos {
		perm, err := access_model.GetUserRepoPermission(ctx, repo, doer)
		if err != nil {
			return nil, false, err
		}
		if !perm.CanRead(unit.TypeCode) {
			delete(repos, id)
			dropped = true
		}
	}
	return repos, dropped, nil
}

// ResetReadableCache forgets every cached readable set (tests).
func ResetReadableCache() {
	readableCache.Purge()
}
