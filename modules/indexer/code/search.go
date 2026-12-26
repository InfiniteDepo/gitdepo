// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package code

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"forgejo.org/models/db"
	"forgejo.org/modules/indexer/code/internal"
)

type Result = internal.Result

type ResultLine = internal.ResultLine

type SearchResultLanguages = internal.SearchResultLanguages

type SearchOptions = internal.SearchOptions

// llu:TrKeysSuffix search.
var CodeSearchOptions = []string{"exact", "union", "fuzzy"}

type SearchMode = internal.CodeSearchMode

const (
	SearchModeExact = internal.CodeSearchModeExact
	SearchModeUnion = internal.CodeSearchModeUnion
	SearchModeFuzzy = internal.CodeSearchModeFuzzy
	SearchModeRegex = internal.CodeSearchModeRegex
	// SearchModeSymbol is a lookup of definitions; results found by it are search-based, not precise.
	SearchModeSymbol = internal.CodeSearchModeSymbol
)

// ErrInvalidQuery is wrapped by the errors of a query that can't be searched for.
var ErrInvalidQuery = internal.ErrInvalidQuery

// SupportsRegex tells if the indexer in use can search by regular expression.
func SupportsRegex() bool {
	r, ok := currentIndexer().(internal.RegexSearcher)
	return ok && r.SupportsRegex()
}

// SupportsSymbols tells if the indexer in use indexes symbols (zoekt only; bleve and Elasticsearch don't).
func SupportsSymbols() bool {
	r, ok := currentIndexer().(internal.SymbolSearcher)
	return ok && r.SupportsSymbols()
}

var (
	// ErrSymbolsNotSupported is returned for the symbol mode on an indexer without symbols.
	ErrSymbolsNotSupported = fmt.Errorf("%w: symbol search is not supported by this indexer", internal.ErrInvalidQuery)
	// ErrInvalidSymbol is returned for a symbol name that isn't an identifier.
	ErrInvalidSymbol = fmt.Errorf("%w: not a symbol name", internal.ErrInvalidQuery)
	// ErrSymbolTooShort is returned for a symbol name under MinRegexLiteral characters over more than MaxRegexRepos repositories.
	ErrSymbolTooShort = fmt.Errorf("%w: a symbol name needs at least %d characters, or a search of at most %d repositories", internal.ErrInvalidQuery, MinRegexLiteral, MaxRegexRepos)

	symbolName = regexp.MustCompile(`^[\p{L}_$][\p{L}\p{N}_$]*$`)
)

// checkSymbol refuses a name that isn't an identifier, and a short one (without a trigram, zoekt reads every
// symbol) over more than MaxRegexRepos repositories.
func checkSymbol(opts *SearchOptions) error {
	if !SupportsSymbols() {
		return ErrSymbolsNotSupported
	}
	if !symbolName.MatchString(opts.Keyword) {
		return ErrInvalidSymbol
	}
	if len(opts.RepoIDs) > MaxRegexRepos && utf8.RuneCountInString(opts.Keyword) < MinRegexLiteral {
		return ErrSymbolTooShort
	}
	return nil
}

// MinRegexLiteral is the shortest literal a regular expression must hold to search more than MaxRegexRepos
// repositories: zoekt narrows a regex to the files holding a trigram of it, and a regex without one reads every file.
const (
	MinRegexLiteral = 3
	MaxRegexRepos   = 100
)

var (
	// ErrRegexTooBroad is returned for a regex without a literal of MinRegexLiteral characters over more than MaxRegexRepos repositories.
	ErrRegexTooBroad = fmt.Errorf("%w: a regular expression needs a literal of at least %d characters, or a search of at most %d repositories", internal.ErrInvalidQuery, MinRegexLiteral, MaxRegexRepos)
	// ErrSearchBusy is returned when every search slot of the process stays taken: the caller may retry later.
	ErrSearchBusy = errors.New("code search is busy, try again later")

	// searchSlots bounds the searches that run at once in this process (2×CPU): a backend builds every match of a
	// file before the display caps apply.
	searchSlots     = make(chan struct{}, 2*runtime.GOMAXPROCS(0))
	searchQueueWait = 5 * time.Second
)

// requiredLiteral is the length in characters of the longest run of literal characters every match of re holds.
func requiredLiteral(re *syntax.Regexp) int {
	switch re.Op {
	case syntax.OpLiteral:
		return len(re.Rune)
	case syntax.OpCapture, syntax.OpPlus:
		return requiredLiteral(re.Sub[0])
	case syntax.OpRepeat:
		if re.Min > 0 {
			return requiredLiteral(re.Sub[0])
		}
	case syntax.OpConcat:
		best, run := 0, 0
		for _, sub := range re.Sub {
			switch sub.Op {
			case syntax.OpLiteral:
				run += len(sub.Rune)
				best = max(best, run)
			case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText,
				syntax.OpWordBoundary, syntax.OpNoWordBoundary:
				run = 0 // zero-width
			default:
				run = 0
				best = max(best, requiredLiteral(sub))
			}
		}
		return best
	case syntax.OpAlternate:
		least := -1
		for _, sub := range re.Sub {
			if n := requiredLiteral(sub); least < 0 || n < least {
				least = n
			}
		}
		return max(least, 0)
	}
	return 0
}

// checkRegex refuses a regex that isn't RE2 syntax, and one too broad for the number of repositories it searches.
func checkRegex(expr string, repos int) error {
	re, err := syntax.Parse(expr, syntax.Perl)
	if err != nil {
		return fmt.Errorf("%w: %w", internal.ErrInvalidQuery, err)
	}
	if repos > MaxRegexRepos && requiredLiteral(re.Simplify()) < MinRegexLiteral {
		return ErrRegexTooBroad
	}
	return nil
}

// takeSearchSlot waits up to searchQueueWait for a search slot; release gives it back.
func takeSearchSlot(ctx context.Context) (release func(), err error) {
	wait := time.NewTimer(searchQueueWait)
	defer wait.Stop()
	select {
	case searchSlots <- struct{}{}:
		return func() { <-searchSlots }, nil
	case <-wait.C:
		return nil, ErrSearchBusy
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ErrSearchBusy
		}
		return nil, ctx.Err()
	}
}

type Results []*Result

// Get the set of repo IDs from a list of search results
func (res Results) RepoIDs() []int64 {
	ids := make([]int64, 0, len(res))
	for _, r := range res {
		if !slices.Contains(ids, r.RepoID) {
			ids = append(ids, r.RepoID)
		}
	}
	return ids
}

func indices(content string, selectionStartIndex, selectionEndIndex int) (int, int) {
	startIndex := selectionStartIndex
	numLinesBefore := 0
	for ; startIndex > 0; startIndex-- {
		if content[startIndex-1] == '\n' {
			if numLinesBefore == 1 {
				break
			}
			numLinesBefore++
		}
	}

	endIndex := selectionEndIndex
	numLinesAfter := 0
	for ; endIndex < len(content); endIndex++ {
		if content[endIndex] == '\n' {
			if numLinesAfter == 1 {
				break
			}
			numLinesAfter++
		}
	}

	return startIndex, endIndex
}

func searchResult(result *internal.SearchResult, startIndex, endIndex int) (*Result, error) {
	formatter := currentIndexer().Formatter()
	if formatter != nil {
		return formatter.Format(result)
	}
	return searchResultCommon(result, startIndex, endIndex)
}

func searchResultCommon(result *internal.SearchResult, startIndex, endIndex int) (*Result, error) {
	startLineNum := 1 + strings.Count(result.Content[:startIndex], "\n")

	var formattedLinesBuffer bytes.Buffer

	contentLines := strings.SplitAfter(result.Content[startIndex:endIndex], "\n")
	lineNums := make([]int, 0, len(contentLines))
	index := startIndex
	var highlightRanges [][3]int
	for i, line := range contentLines {
		var err error
		if index < result.EndIndex &&
			result.StartIndex < index+len(line) &&
			result.StartIndex < result.EndIndex {
			openActiveIndex := max(result.StartIndex-index, 0)
			closeActiveIndex := min(result.EndIndex-index, len(line))
			highlightRanges = append(highlightRanges, [3]int{i, openActiveIndex, closeActiveIndex})
			err = internal.WriteStrings(&formattedLinesBuffer,
				line[:openActiveIndex],
				line[openActiveIndex:closeActiveIndex],
				line[closeActiveIndex:],
			)
		} else {
			err = internal.WriteStrings(&formattedLinesBuffer, line)
		}
		if err != nil {
			return nil, err
		}

		lineNums = append(lineNums, startLineNum+i)
		index += len(line)
	}

	return &Result{
		RepoID:      result.RepoID,
		Branch:      result.Branch,
		Filename:    result.Filename,
		CommitID:    result.CommitID,
		UpdatedUnix: result.UpdatedUnix,
		Language:    result.Language,
		Color:       result.Color,
		Lines:       internal.HighlightSearchResultCode(result.Filename, lineNums, highlightRanges, formattedLinesBuffer.String()),
	}, nil
}

// PerformSearch searches the repositories opts.RepoIDs (none: nothing is searched), which the caller may read, for
// the query in opts.Keyword (see codequery); repo: filters only narrow opts.RepoIDs.
func PerformSearch(ctx context.Context, opts *SearchOptions) (int, Results, []*SearchResultLanguages, error) {
	if opts == nil || len(opts.Keyword) == 0 || len(opts.RepoIDs) == 0 {
		return 0, nil, nil, nil
	}
	if len(opts.Keyword) > internal.MaxKeywordLength || len(opts.Filename) > internal.MaxKeywordLength {
		return 0, nil, nil, fmt.Errorf("%w: longer than %d characters", internal.ErrInvalidQuery, internal.MaxKeywordLength)
	}
	copied := *opts // the query rewrites it, and a caller may search the same options again
	opts = &copied
	if opts.Mode == SearchModeRegex && !SupportsRegex() {
		return 0, nil, nil, internal.ErrRegexNotSupported
	}
	if opts.Mode == SearchModeSymbol { // a symbol name is no query: nothing of it is parsed
		if err := checkSymbol(opts); err != nil {
			return 0, nil, nil, err
		}
	} else if err := prepareQuery(ctx, opts); err != nil {
		return 0, nil, nil, err
	}
	if len(opts.RepoIDs) == 0 { // repo: left none of them
		return 0, nil, nil, nil
	}
	if opts.Paginator != nil {
		skip, take := opts.GetSkipTake()
		if skip >= internal.MaxSearchWindow {
			return 0, nil, nil, nil
		}
		if skip+take > internal.MaxSearchWindow {
			opts.Paginator = db.NewAbsoluteListOptions(skip, internal.MaxSearchWindow-skip)
		}
	}

	indexer, err := activeIndexer(ctx)
	if err != nil {
		return 0, nil, nil, err
	}
	if _, onPods := indexer.(*searchPods); !onPods { // each search pod bounds its own searches
		release, err := takeSearchSlot(ctx)
		if err != nil {
			return 0, nil, nil, err
		}
		defer release()
	}
	total, results, resultLanguages, err := indexer.Search(ctx, opts)
	if err != nil {
		return 0, nil, nil, err
	}

	displayResults := make([]*Result, len(results))

	for i, result := range results {
		// the default branch is the unlabeled one, and zoekt calls it HEAD
		if result.Branch == "HEAD" || (!opts.AllBranches && opts.Branch == "") {
			result.Branch = ""
		}
		startIndex, endIndex := indices(result.Content, result.StartIndex, result.EndIndex)
		displayResults[i], err = searchResult(result, startIndex, endIndex)
		if err != nil {
			return 0, nil, nil, err
		}
		for _, m := range result.Matches {
			displayResults[i].MatchLines = append(displayResults[i].MatchLines, m.LineNumber)
		}
		slices.Sort(displayResults[i].MatchLines)
		displayResults[i].MatchLines = slices.Compact(displayResults[i].MatchLines)
	}
	return int(total), displayResults, resultLanguages, nil
}
