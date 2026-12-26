// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"errors"
	"net/http"
	"strings"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/base"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/setting"
	"forgejo.org/services/context"
	indexer_service "forgejo.org/services/indexer"
)

const tplCodeSearch base.TplName = "admin/code_search"

// CodeSearch shows the state of the code search index and its reindex and purge actions.
func CodeSearch(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.code_search")
	ctx.Data["PageIsAdminCodeSearch"] = true
	status, err := indexer_service.GetCodeIndexStatus(ctx)
	if err != nil && !errors.Is(err, indexer_service.ErrCodeSearchDisabled) {
		ctx.ServerError("GetCodeIndexStatus", err)
		return
	}
	ctx.Data["Status"] = status
	ctx.HTML(http.StatusOK, tplCodeSearch)
}

func codeSearchLink() string {
	return setting.AppSubURL + "/admin/monitor/code_search"
}

// CodeSearchReindex queues the repository named in the form, or every repository with all=true, for a full reindex.
func CodeSearchReindex(ctx *context.Context) {
	var repo *repo_model.Repository
	if ctx.FormString("all") != "true" {
		var err error
		repo, err = repo_model.GetRepositoryByFullName(ctx, strings.TrimSpace(ctx.FormString("repo")))
		if repo_model.IsErrRepoNotExist(err) {
			ctx.Flash.Error(ctx.Tr("admin.code_search.repo_not_found"))
			ctx.Redirect(codeSearchLink())
			return
		} else if err != nil {
			ctx.ServerError("GetRepositoryByFullName", err)
			return
		}
	}
	n, err := indexer_service.ReindexCode(ctx, repo)
	if errors.Is(err, indexer_service.ErrCodeSearchDisabled) {
		ctx.NotFound("", nil)
		return
	} else if err != nil {
		ctx.ServerError("ReindexCode", err)
		return
	}
	ctx.Flash.Success(ctx.Locale.TrPluralString(n, "admin.code_search.reindex_queued", n))
	ctx.Redirect(codeSearchLink())
}

// CodeSearchPurge queues the repositories that are deleted or trashed but may still be in the index.
func CodeSearchPurge(ctx *context.Context) {
	n, err := indexer_service.PurgeCodeOrphans(ctx)
	if errors.Is(err, indexer_service.ErrCodeSearchDisabled) {
		ctx.NotFound("", nil)
		return
	} else if err != nil {
		ctx.ServerError("PurgeCodeOrphans", err)
		return
	}
	ctx.Flash.Success(ctx.Locale.TrPluralString(n, "admin.code_search.purge_queued", n))
	ctx.Redirect(codeSearchLink())
}

// CodeSearchSet rebuilds, switches to or empties an index set of the search pods.
func CodeSearchSet(ctx *context.Context) {
	set, action := ctx.Params("set"), ctx.Params("action")
	err := indexer_service.ChangeCodeIndexSet(ctx, set, action)
	switch {
	case errors.Is(err, indexer_service.ErrCodeSearchDisabled), errors.Is(err, code_indexer.ErrUnknownIndexSet):
		ctx.NotFound("", nil)
		return
	case errors.Is(err, code_indexer.ErrIndexSetNotReady):
		ctx.Flash.Error(ctx.Tr("admin.code_search.sets.not_ready", set))
	case errors.Is(err, code_indexer.ErrIndexSetBusy):
		ctx.Flash.Error(ctx.Tr("admin.code_search.sets.busy", set))
	case err != nil:
		ctx.ServerError("ChangeCodeIndexSet", err)
		return
	case action == "rebuild":
		ctx.Flash.Success(ctx.Tr("admin.code_search.sets.rebuild_started", set))
	case action == "switch":
		ctx.Flash.Success(ctx.Tr("admin.code_search.sets.switched", set))
	default:
		ctx.Flash.Success(ctx.Tr("admin.code_search.sets.emptying", set))
	}
	ctx.Redirect(codeSearchLink())
}
