// Copyright 2021 The Gitea Authors. All rights reserved.
// Copyright 2025 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package explore

import (
	"net/http"

	"forgejo.org/models/db"
	"forgejo.org/modules/base"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/setting"
	"forgejo.org/routers/common"
	"forgejo.org/services/codesearch"
	"forgejo.org/services/context"
)

const (
	// tplExploreCode explore code page template
	tplExploreCode base.TplName = "explore/code"
)

// Code render explore code page
func Code(ctx *context.Context) {
	if !setting.Indexer.RepoIndexerEnabled || setting.Service.Explore.DisableCodePage {
		ctx.Redirect(setting.AppSubURL + "/explore")
		return
	}

	ctx.Data["UsersPageIsDisabled"] = setting.Service.Explore.DisableUsersPage
	ctx.Data["OrganizationsPageIsDisabled"] = setting.Service.Explore.DisableOrganizationsPage
	ctx.Data["IsRepoIndexerEnabled"] = setting.Indexer.RepoIndexerEnabled
	ctx.Data["Title"] = ctx.Tr("explore")
	ctx.Data["PageIsExplore"] = true
	ctx.Data["PageIsExploreCode"] = true
	ctx.Data["PageIsViewCode"] = true

	opts := common.InitCodeSearchOptions(ctx)
	mode := common.CodeSearchIndexerMode(ctx)

	if opts.Keyword == "" {
		ctx.HTML(http.StatusOK, tplExploreCode)
		return
	}

	page := ctx.FormInt("page")
	if page <= 0 {
		page = 1
	}

	report := &code_indexer.SearchReport{CountFacets: true}
	total, searchResults, searchResultLanguages, repoMaps, err := codesearch.Search(ctx, ctx.Doer, 0, nil, &code_indexer.SearchOptions{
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

	ctx.HTML(http.StatusOK, tplExploreCode)
}
