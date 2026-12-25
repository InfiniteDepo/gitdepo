// Copyright 2025 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	gocontext "context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"

	repo_model "forgejo.org/models/repo"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/indexer/code/codequery"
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

// facetFilters finds the repo: and lang: filters of a query (not -repo:): name, then value, quoted or not; a quoted
// literal is matched as a whole (no name), so a filter-like text inside it is left alone.
var facetFilters = regexp.MustCompile(`(?i)"(?:[^"\\]|\\.)*"|(^|\s)(repo|lang|language):("(?:[^"\\]|\\.)*"|\S+)`)

// CodeSearchFacets sets the language and repository counts of a search, and what the indexer ignored of the query,
// on the page. repos holds the repositories of report.Repos (codesearch.Search); nil for a repository page. A click
// on a facet replaces the query's filters of its kind with its own, or removes them when it is the active one.
func CodeSearchFacets(ctx *context.Context, langs []*code_indexer.SearchResultLanguages, report *code_indexer.SearchReport, repos map[int64]*repo_model.Repository) {
	keyword, _ := ctx.Data["Keyword"].(string)
	language, _ := ctx.Data["Language"].(string)
	is := func(name, kind string) bool {
		name = strings.ToLower(name)
		return name == kind || kind == "lang" && name == "language"
	}
	// values are the values of the query's filters of a kind; without is the query without them
	values := func(kind string) (out []string) {
		for _, m := range facetFilters.FindAllStringSubmatch(keyword, -1) {
			if v := m[3]; is(m[2], kind) {
				if strings.HasPrefix(v, `"`) && len(v) > 1 {
					v = strings.NewReplacer(`\"`, `"`, `\\`, `\`).Replace(v[1 : len(v)-1])
				}
				out = append(out, v)
			}
		}
		return out
	}
	without := func(kind string) string {
		return strings.TrimSpace(facetFilters.ReplaceAllStringFunc(keyword, func(m string) string {
			if is(facetFilters.FindStringSubmatch(m)[2], kind) {
				return "" // with the space before it
			}
			return m
		}))
	}
	link := func(kind, filter string, active bool) string {
		q := without(kind)
		if !active {
			q = strings.TrimSpace(q + " " + filter)
		}
		params := url.Values{"q": {q}}
		for key, data := range map[string]string{"mode": "CodeSearchMode", "branch": "SearchBranch", "path": "CodeSearchPath", "l": "Language"} {
			if v, _ := ctx.Data[data].(string); v != "" && !(key == "l" && kind == "lang") {
				params.Set(key, v)
			}
		}
		return "?" + params.Encode()
	}

	queryLangs := values("lang")
	facets := make([]*CodeFacet, 0, len(langs))
	for _, l := range langs {
		filter := "lang:" + l.Language
		if strings.ContainsAny(l.Language, " \"") {
			filter = `lang:"` + strings.ReplaceAll(l.Language, `"`, `\"`) + `"`
		}
		active := strings.EqualFold(language, l.Language) || slices.ContainsFunc(queryLangs, func(v string) bool {
			return strings.EqualFold(codequery.Language(v), l.Language)
		})
		facets = append(facets, &CodeFacet{Name: l.Language, Color: l.Color, Count: l.Count, Active: active, Link: link("lang", filter, active)})
	}
	ctx.Data["CodeSearchLanguages"] = facets

	if report == nil {
		return
	}
	ctx.Data["CodeSearchIgnored"] = strings.Join(report.Ignored, " ")
	if report.Partial {
		ctx.Data["CodeSearchCountsPartial"] = code_indexer.MaxSearchWindow
	}
	queryRepos := values("repo")
	var repoFacets []*CodeFacet
	for _, r := range report.Repos {
		repo := repos[r.RepoID]
		if repo == nil {
			continue
		}
		filter := "repo:^" + regexp.QuoteMeta(repo.FullName()) + "$"
		active := slices.ContainsFunc(queryRepos, func(v string) bool { return strings.EqualFold("repo:"+v, filter) })
		repoFacets = append(repoFacets, &CodeFacet{Name: repo.FullName(), Count: r.Count, Active: active, Link: link("repo", filter, active)})
	}
	ctx.Data["CodeSearchRepos"] = repoFacets
}
