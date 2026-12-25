// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package code

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/indexer/code/codequery"
	"forgejo.org/modules/indexer/code/internal"
)

type SearchReport = internal.SearchReport

type SearchResultRepo = internal.SearchResultRepo

// MaxSearchWindow is how many of the best results a search reaches, and the files partial counts cover.
const MaxSearchWindow = internal.MaxSearchWindow

// narrowBatch bounds the IDs of one query (SQLite allows 999 parameters).
const narrowBatch = 500

// prepareQuery parses opts.Keyword after opts.Mode, narrows opts.RepoIDs by the repo: filters and checks the
// regular expressions against the narrowed set. The indexers that search regular expressions (zoekt, local or on
// search pods) get the parsed query in opts.Query; for the others it rewrites opts to what they can search and
// reports the rest in opts.Report.
func prepareQuery(ctx context.Context, opts *SearchOptions) error {
	bare := codequery.Phrase
	switch opts.Mode {
	case SearchModeUnion, SearchModeFuzzy:
		bare = codequery.Words
	case SearchModeRegex:
		bare = codequery.Regex
	}
	q, err := codequery.Parse(opts.Keyword, bare)
	if err != nil {
		return err
	}
	if opts.RepoIDs, err = narrowRepos(ctx, opts.RepoIDs, q); err != nil {
		return err
	}
	if q.Branch != "" {
		opts.Branch, opts.AllBranches = q.Branch, false
		if len(opts.RepoIDs) == 1 { // the indexers know the default branch only as the unnamed one
			repo, err := repo_model.GetRepositoryByID(ctx, opts.RepoIDs[0])
			if err != nil {
				return err
			}
			if repo.DefaultBranch == q.Branch {
				opts.Branch = ""
			}
		}
	}
	if SupportsRegex() {
		q.Terms(func(n *codequery.Node) {
			if n.Regex && err == nil {
				err = checkRegex(n.Value, len(opts.RepoIDs))
			}
		})
		opts.Query = q
		return err
	}
	ignored, err := fallbackQuery(opts, q)
	if opts.Report != nil {
		opts.Report.Ignored = ignored
	}
	return err
}

// narrowRepos keeps the repositories of ids whose full name (owner/[project/]name, any case) matches a repo: filter
// (one of them, if there is any) and no -repo: filter. It only ever drops IDs: ids is the most a search may see, so a
// repository the caller can't read is never named nor searched, and a filter that names only such repositories
// leaves nothing to search.
func narrowRepos(ctx context.Context, ids []int64, q *codequery.Query) ([]int64, error) {
	if len(q.Repos) == 0 && len(q.NotRepos) == 0 {
		return ids, nil
	}
	compile := func(exprs []string) ([]*regexp.Regexp, error) {
		res := make([]*regexp.Regexp, 0, len(exprs))
		for _, e := range exprs {
			re, err := regexp.Compile("(?i)" + e) // checked by the parser
			if err != nil {
				return nil, err
			}
			res = append(res, re)
		}
		return res, nil
	}
	include, err := compile(q.Repos)
	if err != nil {
		return nil, err
	}
	exclude, err := compile(q.NotRepos)
	if err != nil {
		return nil, err
	}
	matches := func(res []*regexp.Regexp, name string) bool {
		return slices.ContainsFunc(res, func(re *regexp.Regexp) bool { return re.MatchString(name) })
	}
	kept := make([]int64, 0, len(ids))
	for batch := range slices.Chunk(ids, narrowBatch) {
		var repos []*repo_model.Repository
		if err := db.GetEngine(ctx).In("id", batch).Cols("id", "owner_name", "group_id", "group_name", "name").Find(&repos); err != nil {
			return nil, err
		}
		for _, r := range repos {
			name := r.FullName()
			if (len(include) == 0 || matches(include, name)) && !matches(exclude, name) {
				kept = append(kept, r.ID)
			}
		}
	}
	return kept, nil
}

// fallbackQuery sets opts.Keyword, opts.Mode and opts.Language to what an indexer without query support (bleve,
// Elasticsearch) can search of q: its plain terms (one as it is, several as any of them) and its first language.
// It returns the parts it left out.
func fallbackQuery(opts *SearchOptions, q *codequery.Query) ([]string, error) {
	var ignored []string
	ignore := func(part string) {
		if !slices.Contains(ignored, part) {
			ignored = append(ignored, part)
		}
	}
	var words []string
	var walk func(n *codequery.Node, negated bool)
	walk = func(n *codequery.Node, negated bool) {
		switch {
		case n.Kind == codequery.Not:
			ignore("NOT")
			negated = !negated
		case n.Kind == codequery.And:
			ignore("AND")
		case negated:
		case n.Regex:
			ignore("/regex/")
		case n.Kind == codequery.Term:
			words = append(words, n.Value)
		}
		for _, s := range n.Sub {
			walk(s, negated)
		}
	}
	walk(q.Content, false)
	if len(words) == 0 {
		return ignored, fmt.Errorf("%w: this code indexer searches plain terms only, not regular expressions or negated terms", internal.ErrInvalidQuery)
	}
	if len(words) == 1 && q.Content.Kind == codequery.Term {
		opts.Keyword = words[0]
	} else {
		opts.Keyword = strings.Join(words, " ")
		if opts.Mode == SearchModeExact {
			opts.Mode = SearchModeUnion
		}
	}
	for _, lang := range q.Langs {
		if opts.Language == "" {
			opts.Language = lang
		} else if lang != opts.Language {
			ignore("lang:")
		}
	}
	for part, used := range map[string]bool{
		"file:": len(q.Files) > 0, "-file:": len(q.NotFiles) > 0, "case:": q.Case != codequery.CaseAuto, "type:file": q.PathOnly,
	} {
		if used {
			ignore(part)
		}
	}
	slices.Sort(ignored)
	return ignored, nil
}
