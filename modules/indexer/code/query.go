// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package code

import (
	"context"
	"fmt"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode/utf8"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/container"
	"forgejo.org/modules/indexer/code/codequery"
	"forgejo.org/modules/indexer/code/internal"

	"xorm.io/builder"
)

type SearchReport = internal.SearchReport

type SearchResultRepo = internal.SearchResultRepo

// MaxSearchWindow is how many of the best results a search reaches, and the files partial counts cover.
const MaxSearchWindow = internal.MaxSearchWindow

var (
	// narrowBatch bounds the IDs of one query (SQLite allows 999 parameters).
	narrowBatch = 500
	// narrowRows caps the repositories the literal query of narrowRepos reads; past it, ids are read in batches.
	narrowRows = 5000
)

// narrowLiteral is the shortest literal narrowRepos looks up: a shorter one is in most names.
const narrowLiteral = 3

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
		// the indexers know a default branch only as the unnamed one, which is a different name in every repository
		if len(opts.RepoIDs) > 1 {
			return fmt.Errorf("%w: branch: searches one repository; name it with repo:^owner/name$", internal.ErrInvalidQuery)
		}
		opts.Branch, opts.AllBranches = q.Branch, false
		if len(opts.RepoIDs) == 1 {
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
// leaves nothing to search. ids are read in batches of narrowBatch, unless there are more and every filter needs a
// literal of narrowLiteral characters (most do: repo:^org/api$): then one query finds the live repositories that hold
// one, when they are at most narrowRows.
func narrowRepos(ctx context.Context, ids []int64, q *codequery.Query) ([]int64, error) {
	if len(q.Repos) == 0 && len(q.NotRepos) == 0 {
		return ids, nil
	}
	var literals []string
	compile := func(exprs []string) ([]*regexp.Regexp, error) {
		res := make([]*regexp.Regexp, 0, len(exprs))
		for _, e := range exprs {
			re, err := regexp.Compile("(?i)" + e) // checked by the parser
			if err != nil {
				return nil, err
			}
			res = append(res, re)
			literals = append(literals, nameLiteral(e))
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
	cols := []string{"id", "owner_name", "group_id", "group_name", "name"}

	if len(ids) > narrowBatch && !slices.ContainsFunc(literals, func(lit string) bool { return len(lit) < narrowLiteral }) {
		// only a repository holding a filter's literal can match it: the one with -repo: is dropped, the one with
		// repo: kept (with no repo:, every other one)
		cond := builder.NewCond()
		for _, lit := range literals {
			cond = cond.Or(db.BuildCaseInsensitiveLike("owner_name", lit), db.BuildCaseInsensitiveLike("group_name", lit), builder.Like{"lower_name", lit})
		}
		var repos []*repo_model.Repository
		if err := db.GetEngine(ctx).Where(cond).And(builder.Eq{"trashed_unix": 0}).Cols(cols...).Limit(narrowRows + 1).Find(&repos); err != nil {
			return nil, err
		}
		if len(repos) <= narrowRows {
			allowed := container.SetOf(ids...)
			named, dropped := container.Set[int64]{}, container.Set[int64]{}
			for _, r := range repos {
				switch name := r.FullName(); {
				case !allowed.Contains(r.ID):
				case matches(exclude, name):
					dropped.Add(r.ID)
				case matches(include, name):
					named.Add(r.ID)
				}
			}
			return slices.DeleteFunc(slices.Clone(ids), func(id int64) bool {
				return dropped.Contains(id) || len(include) > 0 && !named.Contains(id)
			}), nil
		}
	}

	kept := make([]int64, 0, len(ids))
	for batch := range slices.Chunk(ids, narrowBatch) {
		var repos []*repo_model.Repository
		if err := db.GetEngine(ctx).In("id", batch).Cols(cols...).Find(&repos); err != nil {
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

// nameLiteral is a lowercase ASCII text that every full name the expression matches holds within one of its stored
// parts (owner, project or name: no slash, no @), or "" when there is none.
func nameLiteral(expr string) string {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return ""
	}
	best := ""
	for part := range strings.SplitSeq(requiredText(re.Simplify()), "/") {
		// a project segment @<id> (a project name not stored yet, see FullName) is in no column
		if len(part) > len(best) && !strings.Contains(part, "@") {
			best = part
		}
	}
	for _, c := range best {
		if c >= utf8.RuneSelf { // case folding beyond ASCII (the Kelvin sign is a k) is not the database's
			return ""
		}
	}
	return strings.ToLower(best)
}

// requiredText is the longest literal text every match of re holds (requiredLiteral counts it for the regex
// guards; this one needs the text).
func requiredText(re *syntax.Regexp) string {
	switch re.Op {
	case syntax.OpLiteral:
		return string(re.Rune)
	case syntax.OpCapture, syntax.OpPlus:
		return requiredText(re.Sub[0])
	case syntax.OpRepeat:
		if re.Min > 0 {
			return requiredText(re.Sub[0])
		}
	case syntax.OpConcat:
		best, run := "", ""
		for _, sub := range re.Sub {
			if sub.Op == syntax.OpLiteral { // adjacent literals make one text
				run += string(sub.Rune)
				if len(run) > len(best) {
					best = run
				}
				continue
			}
			run = ""
			if lit := requiredText(sub); len(lit) > len(best) {
				best = lit
			}
		}
		return best
	}
	return ""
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
