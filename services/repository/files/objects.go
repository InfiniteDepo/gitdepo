// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package files

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/log"
)

// How long the cache keeps whether a repository on a routed share has an object. One it has can be removed (a secret
// purge, a gc after a forced push), and its link then leads nowhere until this ends; one it lacks can be pushed.
const (
	objectExistsTTL  = 10 * 60
	objectMissingTTL = 60
	// maxObjectIDs is how many IDs of one repository a request looks up at most, with Git pods on or off (four
	// operations of a pod): the IDs past that count as missing.
	maxObjectIDs = 4 * gitpod.MaxObjects
	// maxObjectNumbers is how many of the IDs of one question may be plain numbers.
	maxObjectNumbers = gitpod.MaxObjects / 2
)

// objectRank puts the IDs most likely to be commits first: full IDs, then words with a letter, then numbers.
func objectRank(id string) int {
	switch {
	case len(id) == 40 || len(id) == 64:
		return 0
	case strings.ContainsAny(id, "abcdef"):
		return 1
	}
	return 2
}

type objectKey struct {
	repoID int64
	id     string
}

// ObjectsExist reports which of ids (full or abbreviated object IDs, as a rendered text links commits) repo has: the
// IDs it has are in the result. The caller has checked that the reader may read the repository's code. An answer is
// kept for the rest of the request, so a page asks once for all its texts and rendering them asks nothing. For a
// repository on a routed share its Git pod answers, gitpod.MaxObjects IDs an operation, and the answers are kept in
// the cache; a pod that fails makes the main instance look itself. A request looks up maxObjectIDs IDs of a
// repository at most, the likeliest first (objectRank), and maxObjectNumbers plain numbers of one question: the IDs past
// them count as missing for the rest of the request.
func ObjectsExist(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, ids []string) map[string]bool {
	exist := make(map[string]bool, len(ids))
	routed := gitpod.Routed(repo.StorageShare)
	conn := cache.GetCache()
	if !routed {
		conn = nil
	}
	seen := make(map[string]bool, len(ids))
	var ask []string
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if known, ok := cache.GetContextData(ctx, "object_exists", objectKey{repo.ID, id}).(bool); ok {
			exist[id] = known
			continue
		}
		if conn != nil {
			if known, ok := conn.Get(objectCacheKey(repo.ID, id)).(string); ok && (known == "1" || known == "0") {
				exist[id] = known == "1"
				cache.SetContextData(ctx, "object_exists", objectKey{repo.ID, id}, known == "1")
				continue
			}
		}
		ask = append(ask, id)
	}
	slices.SortStableFunc(ask, func(a, b string) int { return objectRank(a) - objectRank(b) })
	asked, _ := cache.GetContextData(ctx, "object_exists", objectKey{repoID: repo.ID}).(int)
	keep := min(len(ask), max(0, maxObjectIDs-asked))
	if numbers := slices.IndexFunc(ask, func(id string) bool { return objectRank(id) == 2 }); numbers >= 0 {
		keep = min(keep, numbers+maxObjectNumbers) // a pasted log or table is mostly numbers, and hardly any is a commit
	}
	over := ask[keep:]
	ask = ask[:keep]
	if len(ask) > 0 {
		cache.SetContextData(ctx, "object_exists", objectKey{repoID: repo.ID}, asked+len(ask))
	}
	for len(ask) > 0 {
		chunk := ask
		if routed && len(chunk) > gitpod.MaxObjects {
			chunk = chunk[:gitpod.MaxObjects]
		}
		ask = ask[len(chunk):]
		found, err := readOp(ctx, repo, gitRepo, gitpod.Op{Name: gitpod.OpObjects, Paths: chunk}, func(r io.Reader) ([]bool, error) {
			return git.ReadObjects(r, len(chunk))
		})
		if err != nil {
			if ctx.Err() == nil {
				log.Error("Unable to check %d object IDs of %-v: %v", len(chunk), repo, err)
			}
			break
		}
		for i, id := range chunk {
			exist[id] = found[i]
			cache.SetContextData(ctx, "object_exists", objectKey{repo.ID, id}, found[i])
			if conn != nil {
				value, ttl := "0", int64(objectMissingTTL)
				if found[i] {
					value, ttl = "1", objectExistsTTL
				}
				if err := conn.Put(objectCacheKey(repo.ID, id), value, ttl); err != nil {
					log.Error("Unable to cache an object ID of %-v: %v", repo, err)
				}
			}
		}
	}
	if ctx.Err() == nil {
		for _, id := range append(ask, over...) { // not looked up: not linked, and not asked again by the next text
			cache.SetContextData(ctx, "object_exists", objectKey{repo.ID, id}, false)
		}
	}
	for id, found := range exist {
		if !found {
			delete(exist, id)
		}
	}
	return exist
}

func objectCacheKey(repoID int64, id string) string {
	return fmt.Sprintf("object:%d:%s", repoID, id)
}

// Lockables returns, for each of paths in the commit commitID (a full ID), whether the commit has a file there and
// whether its attributes make it lockable: what the LFS locks page shows. The caller has checked permissions. For a
// repository on a routed share its Git pod answers with one operation; a pod that fails makes the main instance look
// itself.
func Lockables(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, commitID string, paths []string) (linkable, lockable []bool, err error) {
	type flags struct{ linkable, lockable []bool }
	f, err := readOp(ctx, repo, gitRepo, gitpod.Op{Name: gitpod.OpLockables, Commit: commitID, Paths: paths}, func(r io.Reader) (flags, error) {
		linkable, lockable, err := git.ReadLockables(r, len(paths))
		return flags{linkable, lockable}, err
	})
	return f.linkable, f.lockable, err
}
