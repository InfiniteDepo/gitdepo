// Copyright 2025 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	gocontext "context"
	"errors"
	"net/url"
	"regexp"
	"strings"

	repo_model "forgejo.org/models/repo"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/setting"
	"forgejo.org/services/context"
)

type CodeSearchOptions struct {
	Language, Keyword, Path string
}

// Parses the common code search options from the context
// This functions takes care of the following ctx.Data fields
// - Keyword
// - Language
// - CodeSearchPath
func InitCodeSearchOptions(ctx *context.Context) (opts CodeSearchOptions) {
	opts.Language = ctx.FormTrim("l")
	opts.Keyword = ctx.FormTrim("q")
	opts.Path = ctx.FormTrim("path")

	ctx.Data["Keyword"] = opts.Keyword
	ctx.Data["Language"] = opts.Language
	ctx.Data["CodeSearchPath"] = opts.Path

	return opts
}

// Returns the indexer mode to be used by the code indexer
// Also sets the ctx.Data fields "CodeSearchMode" and "CodeSearchOptions"
//
// NOTE:
// This is separate from `InitCodeSearchOptions`
// since this is specific the indexer and only used
// where git-grep is not available.
func CodeSearchIndexerMode(ctx *context.Context) (mode code_indexer.SearchMode) {
	mode = code_indexer.SearchModeExact
	if m := ctx.FormTrim("mode"); m == "union" {
		mode = code_indexer.SearchModeUnion
	} else if m == "regexp" && code_indexer.SupportsRegex() {
		mode = code_indexer.SearchModeRegex
	} else if m == "fuzzy" || ctx.FormBool("fuzzy") {
		if setting.Indexer.RepoIndexerEnableFuzzy {
			mode = code_indexer.SearchModeFuzzy
		} else {
			mode = code_indexer.SearchModeUnion
		}
	}
	ctx.Data["CodeSearchOptions"] = code_indexer.CodeSearchOptions
	ctx.Data["CodeSearchMode"] = mode.String()

	return mode
}

// CodeSearchError shows a code search error on the page: a refused query or a busy search as a message, an
// unavailable indexer as such. It is false when it answered the request with a server error.
func CodeSearchError(ctx *context.Context, err error) bool {
	switch {
	case err == nil:
		ctx.Data["CodeIndexerUnavailable"] = !code_indexer.IsAvailable(ctx)
	case errors.Is(err, code_indexer.ErrInvalidQuery):
		ctx.Data["CodeSearchError"] = err.Error()
	case errors.Is(err, code_indexer.ErrSearchBusy):
		ctx.Data["CodeSearchError"] = ctx.Locale.TrString("search.code_search_busy")
	case errors.Is(err, gocontext.Canceled):
		return false // the client is gone
	case code_indexer.IsAvailable(ctx):
		ctx.ServerError("SearchResults", err)
		return false
	default:
		ctx.Data["CodeIndexerUnavailable"] = true
	}
	return true
}

// CodeFacet is a language or repository of the results of a code search, with the link that adds its filter to the
// query, or removes it when the query has it already (Active).
type CodeFacet struct {
	Name, Color string
	Count       int
	Active      bool
	Link        string
}

// CodeSearchFacets sets the language and repository counts of a search, and what the indexer ignored of the query,
// on the page. repos holds the repositories of report.Repos (codesearch.Search); nil for a repository page.
func CodeSearchFacets(ctx *context.Context, langs []*code_indexer.SearchResultLanguages, report *code_indexer.SearchReport, repos map[int64]*repo_model.Repository) {
	keyword, _ := ctx.Data["Keyword"].(string)
	language, _ := ctx.Data["Language"].(string)
	link := func(filter string, active bool) string {
		q := " " + keyword + " "
		if active {
			q = strings.Replace(q, " "+filter+" ", " ", 1)
		} else {
			q += filter
		}
		params := url.Values{"q": {strings.TrimSpace(q)}}
		for key, data := range map[string]string{"mode": "CodeSearchMode", "branch": "SearchBranch", "path": "CodeSearchPath", "l": "Language"} {
			if v, _ := ctx.Data[data].(string); v != "" && !(key == "l" && active) {
				params.Set(key, v)
			}
		}
		return "?" + params.Encode()
	}
	has := func(filter string) bool { return strings.Contains(" "+keyword+" ", " "+filter+" ") }

	facets := make([]*CodeFacet, 0, len(langs))
	for _, l := range langs {
		filter := "lang:" + l.Language
		if strings.ContainsAny(l.Language, " \"") {
			filter = `lang:"` + strings.ReplaceAll(l.Language, `"`, `\"`) + `"`
		}
		active := has(filter) || language == l.Language
		facets = append(facets, &CodeFacet{Name: l.Language, Color: l.Color, Count: l.Count, Active: active, Link: link(filter, active)})
	}
	ctx.Data["CodeSearchLanguages"] = facets

	if report == nil {
		return
	}
	ctx.Data["CodeSearchIgnored"] = strings.Join(report.Ignored, " ")
	if report.Partial {
		ctx.Data["CodeSearchCountsPartial"] = code_indexer.MaxSearchWindow
	}
	var repoFacets []*CodeFacet
	for _, r := range report.Repos {
		repo := repos[r.RepoID]
		if repo == nil {
			continue
		}
		filter := "repo:^" + regexp.QuoteMeta(repo.FullName()) + "$"
		active := has(filter)
		repoFacets = append(repoFacets, &CodeFacet{Name: repo.FullName(), Count: r.Count, Active: active, Link: link(filter, active)})
	}
	ctx.Data["CodeSearchRepos"] = repoFacets
}
