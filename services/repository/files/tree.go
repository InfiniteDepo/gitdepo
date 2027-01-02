// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package files

import (
	"context"
	"fmt"
	"math"
	"net/url"

	"forgejo.org/models"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
)

// objectID returns the full ID of the object a name stands for. For a repository on a routed share that isn't open
// (gitRepo is nil) a full ID is taken as it is, and the commit of a branch or a tag comes from the database; the
// repository is opened for anything else.
func objectID(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, name string) (string, error) {
	if gitRepo == nil && gitpod.Routed(repo.StorageShare) {
		if format := git.ObjectFormatFromName(repo.ObjectFormatName); len(name) == format.FullLength() && format.IsValid(name) {
			return name, nil
		}
		if id, _ := git_model.RefCommitID(ctx, repo, name); id != "" {
			return id, nil
		}
	}
	gitRepo, done, err := localRepo(ctx, repo, gitRepo)
	if err != nil {
		return "", err
	}
	defer done()
	id, err := gitRepo.ConvertToGitID(name)
	if err != nil {
		return "", err
	}
	return id.String(), nil
}

// GetTreeBySHA get the GitTreeResponse of a repository using a sha hash. The caller has checked permissions. For a
// repository on a routed share its Git pod lists the tree with one operation.
func GetTreeBySHA(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository, sha string, page, perPage int, recursive bool) (*api.GitTreeResponse, error) {
	if perPage <= 0 || perPage > setting.API.DefaultGitTreesPerPage {
		perPage = setting.API.DefaultGitTreesPerPage
	}
	if page <= 0 {
		page = 1
	}
	// an operation takes an ID only; sha may also name a branch or a tag
	id, err := objectID(ctx, repo, gitRepo, sha)
	if err != nil {
		return nil, models.ErrSHANotFound{SHA: sha}
	}
	skip := math.MaxInt // a page past the end of any tree
	if page-1 <= math.MaxInt/perPage {
		skip = perPage * (page - 1)
	}
	list, err := readOp(ctx, repo, gitRepo, gitpod.Op{Name: gitpod.OpTree, Commit: id, Full: recursive, Skip: skip, Limit: perPage}, git.ReadTreeList)
	if err != nil {
		if git.IsErrNotExist(err) {
			return nil, models.ErrSHANotFound{SHA: sha}
		}
		return nil, err
	}
	apiURL := repo.APIURL()
	tree := &api.GitTreeResponse{SHA: list.ID, URL: apiURL + "/git/trees/" + url.PathEscape(list.ID), Page: page, TotalCount: list.Total}
	if len(list.Entries) == 0 {
		return tree, nil
	}
	tree.Truncated = list.Total > perPage
	tree.Entries = make([]api.GitEntry, len(list.Entries))
	for i, e := range list.Entries {
		entry := api.GitEntry{Path: e.Path, Mode: fmt.Sprintf("%06o", e.Mode), Type: "blob", Size: e.Size, SHA: e.ID, URL: apiURL + "/git/blobs/" + e.ID}
		switch e.Mode {
		case git.EntryModeTree:
			entry.Type, entry.URL = "tree", apiURL+"/git/trees/"+e.ID
		case git.EntryModeCommit:
			// In Github Rest API Version=2022-11-28, if a tree entry is a submodule,
			// its url will be returned as an empty string.
			entry.Type, entry.URL = "commit", ""
		}
		tree.Entries[i] = entry
	}
	return tree, nil
}
