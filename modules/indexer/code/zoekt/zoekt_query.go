// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build unix && !openbsd

package zoekt

import (
	"cmp"
	"fmt"
	"regexp/syntax"
	"slices"
	"strings"

	"forgejo.org/modules/indexer/code/codequery"
	"forgejo.org/modules/indexer/code/internal"

	"github.com/go-enry/go-enry/v2"
	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/query"
)

// parsedQuery maps a parsed query (but its repo: filters, which narrowed the repository IDs) to a zoekt query: the
// content terms, then the file and language filters.
func parsedQuery(q *codequery.Query) (query.Q, error) {
	content, err := contentQuery(q, q.Content)
	if err != nil {
		return nil, err
	}
	parts := []query.Q{content}
	for _, f := range q.Files {
		re, err := parseRegex(f)
		if err != nil {
			return nil, err
		}
		parts = append(parts, &query.Regexp{Regexp: re, FileName: true, CaseSensitive: q.Case == codequery.CaseYes})
	}
	for _, f := range q.NotFiles {
		re, err := parseRegex(f)
		if err != nil {
			return nil, err
		}
		parts = append(parts, &query.Not{Child: &query.Regexp{Regexp: re, FileName: true, CaseSensitive: q.Case == codequery.CaseYes}})
	}
	if len(q.Langs) > 0 {
		langs := make([]query.Q, 0, len(q.Langs))
		for _, lang := range q.Langs {
			if lang == "Plain Text" {
				lang = "" // normalizeLanguage
			}
			langs = append(langs, &query.Language{Language: lang})
		}
		parts = append(parts, query.NewOr(langs...))
	}
	return query.NewAnd(parts...), nil
}

func parseRegex(expr string) (*syntax.Regexp, error) {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", internal.ErrInvalidQuery, err)
	}
	return re, nil
}

// contentQuery maps the content: terms match the content, or with type:file the path. Without case:, a literal with
// an uppercase letter matches case-sensitively and a regular expression doesn't, as the exact and regex modes did.
func contentQuery(q *codequery.Query, n *codequery.Node) (query.Q, error) {
	switch n.Kind {
	case codequery.Term:
		sensitive := q.Case == codequery.CaseYes || q.Case == codequery.CaseAuto && !n.Regex && strings.ToLower(n.Value) != n.Value
		if !n.Regex {
			return &query.Substring{Pattern: n.Value, Content: !q.PathOnly, FileName: q.PathOnly, CaseSensitive: sensitive}, nil
		}
		re, err := parseRegex(n.Value)
		if err != nil {
			return nil, err
		}
		return &query.Regexp{Regexp: re, Content: !q.PathOnly, FileName: q.PathOnly, CaseSensitive: sensitive}, nil
	case codequery.Not:
		child, err := contentQuery(q, n.Sub[0])
		if err != nil {
			return nil, err
		}
		return &query.Not{Child: child}, nil
	}
	subs := make([]query.Q, 0, len(n.Sub))
	for _, s := range n.Sub {
		sub, err := contentQuery(q, s)
		if err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}
	if n.Kind == codequery.Or {
		return query.NewOr(subs...), nil
	}
	return query.NewAnd(subs...), nil
}

// countFacets tells if the caller shows the language and repository counts (opts.Report.CountFacets).
func countFacets(opts *internal.SearchOptions) bool {
	return opts.Report != nil && opts.Report.CountFacets
}

// displayCount is how many of the best files zoekt returns: the results up to the page, or the whole window when the
// caller shows the counts, which cover the returned files; the first page alone would count only its own files.
// Report.Partial marks counts of a window that holds fewer files than match.
func displayCount(opts *internal.SearchOptions, upToPage int) int {
	if countFacets(opts) {
		return internal.MaxSearchWindow
	}
	return min(upToPage, internal.MaxSearchWindow)
}

// countRepos counts the files per repository, most first.
func countRepos(files []zoekt.FileMatch) []*internal.SearchResultRepo {
	counts := map[int64]int{}
	for _, f := range files {
		counts[int64(f.RepositoryID)]++
	}
	repos := make([]*internal.SearchResultRepo, 0, len(counts))
	for id, n := range counts {
		repos = append(repos, &internal.SearchResultRepo{RepoID: id, Count: n})
	}
	slices.SortFunc(repos, func(a, b *internal.SearchResultRepo) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.RepoID, b.RepoID))
	})
	return repos
}

// pathResults are the hits of a type:file search: the files, without lines.
func pathResults(files []zoekt.FileMatch) []*internal.SearchResult {
	results := make([]*internal.SearchResult, 0, len(files))
	for _, f := range files {
		lang := normalizeLanguage(f.Language)
		results = append(results, &internal.SearchResult{
			RepoID:   int64(f.RepositoryID),
			Branch:   firstBranch(f.Branches),
			Filename: f.FileName,
			CommitID: f.Version,
			Language: lang,
			Color:    enry.GetColor(lang),
			Score:    f.Score,
		})
	}
	return results
}
