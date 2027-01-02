// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"net/http"
	"sort"

	"forgejo.org/modules/git"
	"forgejo.org/modules/util"
	"forgejo.org/services/context"
	files_service "forgejo.org/services/repository/files"

	"github.com/go-enry/go-enry/v2"
)

// treeListPage is how many entries TreeList asks for at a time: one operation for all but the largest repositories.
const treeListPage = 100000

// TreeList get all files' entries of a repository
func TreeList(ctx *context.Context) {
	files := []string{}
	for skip := 0; ; skip += treeListPage {
		list, _, err := files_service.OpenTree(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, ctx.Repo.CommitID, "", true, false, false, skip, treeListPage)
		// a full commit ID of a page without the repository, which no commit has, or which is the ID of a tree
		if git.IsErrNotExist(err) || err == nil && ctx.Repo.NoGitRepo && list.OfTree {
			ctx.NotFound("OpenTree", err)
			return
		} else if err != nil {
			ctx.ServerError("OpenTree", err)
			return
		}
		for _, entry := range list.Entries {
			if entry.Mode != git.EntryModeTree && entry.Mode != git.EntryModeCommit && !enry.IsVendor(entry.Path) {
				files = append(files, entry.Path)
			}
		}
		if len(list.Entries) == 0 || skip+len(list.Entries) >= list.Total {
			break
		}
	}
	sort.Slice(files, func(i, j int) bool { return util.NaturalSortLess(files[i], files[j]) })
	ctx.JSON(http.StatusOK, files)
}
