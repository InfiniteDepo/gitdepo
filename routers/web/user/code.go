// Copyright 2022 The Gitea Authors. All rights reserved.
// Copyright 2025 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package user

import (
	"net/http"

	"forgejo.org/models/db"
	"forgejo.org/modules/base"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/setting"
	"forgejo.org/routers/common"
	shared_user "forgejo.org/routers/web/shared/user"
	"forgejo.org/services/codesearch"
	"forgejo.org/services/context"
)

const (
	tplUserCode base.TplName = "user/code"
)

// CodeSearch render user/organization code search page
func CodeSearch(ctx *context.Context) {
	if !setting.Indexer.RepoIndexerEnabled {
		ctx.Redirect(ctx.ContextUser.HomeLink())
		return
	}
	shared_user.PrepareContextForProfileBigAvatar(ctx)
	shared_user.RenderUserHeader(ctx)

	if err := shared_user.LoadHeaderCount(ctx); err != nil {
		ctx.ServerError("LoadHeaderCount", err)
		return
	}

	ctx.Data["IsPackageEnabled"] = setting.Packages.Enabled
	ctx.Data["IsRepoIndexerEnabled"] = setting.Indexer.RepoIndexerEnabled
	ctx.Data["IsCodePage"] = true
	ctx.Data["Title"] = ctx.Tr("explore.code")

	opts := common.InitCodeSearchOptions(ctx)
	mode := common.CodeSearchIndexerMode(ctx)

	if opts.Keyword == "" {
		ctx.HTML(http.StatusOK, tplUserCode)
		return
	}

	page := ctx.FormInt("page")
	if page <= 0 {
		page = 1
	}

	report := &code_indexer.SearchReport{CountFacets: true}
	total, searchResults, searchResultLanguages, repoMaps, err := codesearch.Search(ctx, ctx.Doer, ctx.ContextUser.ID, nil, &code_indexer.SearchOptions{
		Keyword:  opts.Keyword,
		Mode:     mode,
		Language: opts.Language,
		Filename: opts.Path,
		Report:   report,
		Paginator: &db.ListOptions{
			Page:     page,
			PageSize: setting.UI.RepoSearchPagingNum,
		},
	})
	if !common.CodeSearchError(ctx, err) {
		return
	}
	ctx.Data["RepoMaps"] = repoMaps
	ctx.Data["SearchResults"] = searchResults
	common.CodeSearchFacets(ctx, searchResultLanguages, report, repoMaps)

	pager := context.NewPagination(total, setting.UI.RepoSearchPagingNum, page, 5)
	pager.SetDefaultParams(ctx)
	pager.AddParam(ctx, "l", "Language")
	pager.AddParam(ctx, "mode", "CodeSearchMode")
	ctx.Data["Page"] = pager

	ctx.HTML(http.StatusOK, tplUserCode)
}
