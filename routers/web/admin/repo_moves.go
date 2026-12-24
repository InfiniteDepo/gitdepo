// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"net/http"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/base"
	"forgejo.org/modules/container"
	"forgejo.org/services/context"
)

const tplRepoMoves base.TplName = "admin/repo_moves"

// maxListedRepoMoves bounds the moves the page lists: the ones that run, then the newest.
const maxListedRepoMoves = 100

// RepoMoves lists the moves of repositories to other storage locations, the ones that run first.
func RepoMoves(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.repo_moves")
	ctx.Data["PageIsAdminRepoMoves"] = true

	moves, err := repo_model.FindRecentRepoMoves(ctx, maxListedRepoMoves)
	if err != nil {
		ctx.ServerError("FindRecentRepoMoves", err)
		return
	}
	ids := make(container.Set[int64], len(moves))
	for _, m := range moves {
		ids.Add(m.RepoID)
	}
	repos, err := repo_model.GetRepositoriesMapByIDs(ctx, ids.Values())
	if err != nil {
		ctx.ServerError("GetRepositoriesMapByIDs", err)
		return
	}
	ctx.Data["Moves"] = moves
	ctx.Data["Repos"] = repos
	ctx.HTML(http.StatusOK, tplRepoMoves)
}
