// Copyright 2017 The Gitea Authors. All rights reserved.
// Copyright 2025 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"forgejo.org/models/db"
	"forgejo.org/modules/base"
	"forgejo.org/modules/git"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/setting"
	"forgejo.org/routers/common"
	"forgejo.org/services/context"
)

const tplSearch base.TplName = "repo/search"

type searchMode int

const (
	ExactSearchMode searchMode = iota
	UnionSearchMode
	FuzzySearchMode
	RegExpSearchMode
)

func searchModeFromString(s string) searchMode {
	switch s {
	case "union":
		return UnionSearchMode
	case "fuzzy":
		return FuzzySearchMode
	case "regexp":
		return RegExpSearchMode
	default:
		return ExactSearchMode
	}
}

func (m searchMode) ToIndexer() code_indexer.SearchMode {
	if m == ExactSearchMode {
		return code_indexer.SearchModeExact
	}
	if setting.Indexer.RepoIndexerEnableFuzzy && m == FuzzySearchMode {
		return code_indexer.SearchModeFuzzy
	}
	if m == RegExpSearchMode && code_indexer.SupportsRegex() {
		return code_indexer.SearchModeRegex
	}
	return code_indexer.SearchModeUnion
}

func (m searchMode) ToGitGrep() git.GrepMode {
	switch m {
	case RegExpSearchMode:
		return git.RegExpGrepMode
	case UnionSearchMode:
		return git.FixedAnyGrepMode
	default:
		return git.FixedGrepMode
	}
}

// searchBranch reads the branch to search from the form and sets the data of the selector. Only
// indexed branches are accepted, anything else is the default branch.
func searchBranch(ctx *context.Context) (branch string, all, ok bool) {
	branches, err := code_indexer.IndexedBranchNames(ctx, ctx.Repo.Repository)
	if err != nil {
		ctx.ServerError("IndexedBranchNames", err)
		return "", false, false
	}
	ctx.Data["SearchBranches"] = branches

	switch b := ctx.FormTrim("branch"); {
	case b == "all":
		all = true
	case slices.Contains(branches, b):
		branch = b
	}
	if all {
		ctx.Data["SearchBranch"] = "all"
	} else {
		ctx.Data["SearchBranch"] = branch
	}
	return branch, all, true
}

// Search render repository search page
func Search(ctx *context.Context) {
	opts := common.InitCodeSearchOptions(ctx)
	mode := ExactSearchMode
	if modeStr := ctx.FormString("mode"); len(modeStr) > 0 {
		mode = searchModeFromString(modeStr)
	} else if ctx.FormOptionalBool("fuzzy").ValueOrDefault(true) &&
		setting.Indexer.RepoIndexerEnableFuzzy { // for backward compatibility in links
		mode = FuzzySearchMode
	}

	// a search at a chosen branch, tag or commit is exact: git grep, indexed or not
	useIndexer := setting.Indexer.RepoIndexerEnabled && ctx.Params("*") == ""
	ctx.Data["PageIsViewCode"] = true
	ctx.Data["CodeIndexerDisabled"] = !useIndexer
	if useIndexer {
		ctx.Data["CodeSearchOptions"] = code_indexer.CodeSearchOptions
	} else {
		ctx.Data["CodeSearchOptions"] = git.GrepSearchOptions
	}

	var (
		branch      string
		allBranches bool
	)
	if useIndexer {
		var ok bool
		if branch, allBranches, ok = searchBranch(ctx); !ok {
			return
		}
	}

	if opts.Keyword == "" {
		if useIndexer {
			ctx.Data["CodeSearchMode"] = mode.ToIndexer().String()
		} else {
			ctx.Data["CodeSearchMode"] = mode.ToGitGrep().String()
		}
		ctx.HTML(http.StatusOK, tplSearch)
		return
	}

	page := ctx.FormInt("page")
	if page <= 0 {
		page = 1
	}

	var total int
	var searchResults []*code_indexer.Result
	var searchResultLanguages []*code_indexer.SearchResultLanguages
	if useIndexer {
		m := mode.ToIndexer()
		ctx.Data["CodeSearchMode"] = m.String()

		var err error
		total, searchResults, searchResultLanguages, err = code_indexer.PerformSearch(ctx, &code_indexer.SearchOptions{
			RepoIDs:     []int64{ctx.Repo.Repository.ID},
			Keyword:     opts.Keyword,
			Mode:        m,
			Language:    opts.Language,
			Filename:    opts.Path,
			Branch:      branch,
			AllBranches: allBranches,
			Paginator: &db.ListOptions{
				Page:     page,
				PageSize: setting.UI.RepoSearchPagingNum,
			},
		})
		if errors.Is(err, code_indexer.ErrInvalidQuery) {
			ctx.Data["CodeSearchError"] = err.Error()
		} else if err != nil {
			if code_indexer.IsAvailable(ctx) {
				ctx.ServerError("SearchResults", err)
				return
			}
			ctx.Data["CodeIndexerUnavailable"] = true
		} else {
			ctx.Data["CodeIndexerUnavailable"] = !code_indexer.IsAvailable(ctx)
		}
	} else {
		m := mode.ToGitGrep()
		ctx.Data["CodeSearchMode"] = m.String()

		res, err := git.GrepSearch(ctx, ctx.Repo.GitRepo, opts.Keyword, git.GrepOptions{
			ContextLineNumber: 1,
			RefName:           ctx.Repo.CommitID, // never a name: a branch and a tag can share one
			Filename:          opts.Path,
			Mode:              m,
		})
		if err != nil && m == git.RegExpGrepMode && git.IsErrorExitCode(err, 128) {
			ctx.Data["CodeSearchError"] = ctx.Tr("search.invalid_regexp")
		} else if err != nil {
			ctx.ServerError("GrepSearch", err)
			return
		}
		total = len(res)
		pageStart := min((page-1)*setting.UI.RepoSearchPagingNum, len(res))
		pageEnd := min(page*setting.UI.RepoSearchPagingNum, len(res))
		res = res[pageStart:pageEnd]
		for _, r := range res {
			searchResults = append(searchResults, &code_indexer.Result{
				RepoID:   ctx.Repo.Repository.ID,
				Filename: r.Filename,
				CommitID: ctx.Repo.CommitID,
				// UpdatedUnix: not supported yet
				// Language:    not supported yet
				// Color:       not supported yet
				Lines: code_indexer.HighlightSearchResultCode(
					r.Filename, r.LineNumbers, r.HighlightedRanges,
					strings.Join(r.LineCodes, "\n"),
				),
			})
		}
	}

	ctx.Data["Repo"] = ctx.Repo.Repository
	ctx.Data["SourcePath"] = ctx.Repo.Repository.Link()
	ctx.Data["SearchResults"] = searchResults
	ctx.Data["SearchResultLanguages"] = searchResultLanguages

	pager := context.NewPagination(total, setting.UI.RepoSearchPagingNum, page, 5)
	pager.SetDefaultParams(ctx)
	pager.AddParam(ctx, "l", "Language")
	pager.AddParam(ctx, "mode", "CodeSearchMode")
	pager.AddParam(ctx, "path", "CodeSearchPath")
	pager.AddParam(ctx, "branch", "SearchBranch")
	ctx.Data["Page"] = pager

	ctx.HTML(http.StatusOK, tplSearch)
}
