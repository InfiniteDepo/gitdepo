// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package code

import (
	"context"
	"regexp/syntax"
	"testing"
	"time"

	"forgejo.org/models/db"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func repoIDs(n int) []int64 {
	ids := make([]int64, n)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	return ids
}

// Nothing is searched without a set of repositories: an empty set is never "all".
func TestPerformSearchNeedsRepoIDs(t *testing.T) {
	rec := &searchRecorder{Indexer: internal.NewDummyIndexer()}
	useIndexer(t, rec)
	total, res, langs, err := PerformSearch(context.Background(), &SearchOptions{Keyword: "a", Paginator: &db.ListOptions{Page: 1, PageSize: 10}})
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, res)
	assert.Empty(t, langs)
	assert.Nil(t, rec.opts, "backend asked without a set of repositories")
}

func TestRequiredLiteral(t *testing.T) {
	for re, want := range map[string]int{
		"abc":          3,
		"ab":           2,
		"a.c":          1,
		"foo.*bar":     3,
		"^func main":   9,
		"(abcd)":       4,
		"(abcd)+":      4,
		"(abcd)*":      0,
		"(abcd)?":      0,
		"(abcd){2,}":   4,
		"abc|de":       2,
		"abc|def":      3,
		"[a-z]+":       0,
		".*":           0,
		`\w+Error`:     5,
		"(?i)abc":      3,
		"x(abc|abd)":   2, // conservative: runs are not joined across a group
		"x(abcd|abce)": 3,
		"a\\b":         1,
		"abc|":         0,
		"(?:ab){0,3}x": 1,
	} {
		parsed, err := syntax.Parse(re, syntax.Perl)
		require.NoError(t, err, re)
		assert.Equal(t, want, requiredLiteral(parsed.Simplify()), re)
	}
}

// A regex needs a literal of 3 characters, or a search of at most 100 repositories; only RE2 syntax is accepted.
func TestPerformSearchRegexGuard(t *testing.T) {
	rec := &searchRecorder{Indexer: internal.NewDummyIndexer(), regex: true}
	useIndexer(t, rec)
	page := &db.ListOptions{Page: 1, PageSize: 10}
	regex := func(kw string, repos int) error {
		rec.opts = nil
		return search(&SearchOptions{Keyword: kw, Mode: SearchModeRegex, RepoIDs: repoIDs(repos), Paginator: page})
	}

	for _, kw := range []string{"a.b", "[a-z]+", ".*", "ab|cde", "(abc)?"} {
		require.ErrorIs(t, regex(kw, MaxRegexRepos+1), ErrRegexTooBroad, kw)
		require.ErrorIs(t, regex(kw, MaxRegexRepos+1), internal.ErrInvalidQuery, kw)
		assert.Nil(t, rec.opts, "backend asked for %q", kw)
		require.NoError(t, regex(kw, MaxRegexRepos), kw)
		require.NotNil(t, rec.opts, kw)
	}
	for _, kw := range []string{"abc", "foo.*bar", `\bmain\(`, "(?i)TODO"} {
		require.NoError(t, regex(kw, MaxRegexRepos+1), kw)
	}

	// Perl-only syntax (lookaround, backreferences, possessive quantifiers) is refused whatever the scope
	for _, kw := range []string{"(?=abc)", "(?<=abc)x", `(abc)\1`, "abc++", "(?!abc)"} {
		err := regex(kw, 1)
		require.ErrorIs(t, err, internal.ErrInvalidQuery, kw)
		require.NotErrorIs(t, err, ErrRegexTooBroad, kw)
		assert.Nil(t, rec.opts, "backend asked for %q", kw)
	}

	// the guard is for regular expressions only
	require.NoError(t, search(&SearchOptions{Keyword: "a", RepoIDs: repoIDs(MaxRegexRepos + 1), Paginator: page}))
}

// blockingIndexer holds every search until release is closed.
type blockingIndexer struct {
	internal.Indexer
	started chan struct{}
	release chan struct{}
}

func (b *blockingIndexer) Search(context.Context, *internal.SearchOptions) (int64, []*internal.SearchResult, []*internal.SearchResultLanguages, error) {
	b.started <- struct{}{}
	<-b.release
	return 0, nil, nil, nil
}

// At most 2×CPU searches run at once; one beyond waits, then is refused as busy (not as an invalid query).
func TestPerformSearchConcurrencyLimit(t *testing.T) {
	defer test.MockVariableValue(&searchQueueWait, 20*time.Millisecond)()
	limit := cap(searchSlots)
	require.Positive(t, limit)

	idx := &blockingIndexer{Indexer: internal.NewDummyIndexer(), started: make(chan struct{}, limit+1), release: make(chan struct{})}
	useIndexer(t, idx)

	done := make(chan error, limit)
	for range limit {
		go func() {
			done <- search(&SearchOptions{Keyword: "a", Paginator: &db.ListOptions{Page: 1, PageSize: 10}})
		}()
	}
	for range limit {
		<-idx.started
	}

	err := search(&SearchOptions{Keyword: "a", Paginator: &db.ListOptions{Page: 1, PageSize: 10}})
	require.ErrorIs(t, err, ErrSearchBusy)
	require.NotErrorIs(t, err, internal.ErrInvalidQuery)
	assert.Empty(t, idx.started, "a search beyond the limit reached the backend")

	// a search whose context ends while it waits is busy too, not an internal error
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Millisecond)
	defer cancel()
	_, _, _, err = PerformSearch(ctx, &SearchOptions{Keyword: "a", RepoIDs: []int64{1}, Paginator: &db.ListOptions{Page: 1, PageSize: 10}})
	require.ErrorIs(t, err, ErrSearchBusy)

	close(idx.release)
	for range limit {
		require.NoError(t, <-done)
	}
	assert.Empty(t, searchSlots, "slots not given back")
	require.NoError(t, search(&SearchOptions{Keyword: "a", Paginator: &db.ListOptions{Page: 1, PageSize: 10}}))
	assert.Empty(t, searchSlots)
}

type panickingIndexer struct{ internal.Indexer }

func (panickingIndexer) Search(context.Context, *internal.SearchOptions) (int64, []*internal.SearchResult, []*internal.SearchResultLanguages, error) {
	panic("search failed")
}

// A search that panics gives its slot back: recovered panics never leave every later search busy.
func TestPerformSearchPanicReleasesSlot(t *testing.T) {
	useIndexer(t, panickingIndexer{internal.NewDummyIndexer()})
	for range cap(searchSlots) + 1 {
		assert.Panics(t, func() { _ = search(&SearchOptions{Keyword: "a", Paginator: &db.ListOptions{Page: 1, PageSize: 10}}) })
		assert.Empty(t, searchSlots)
	}
}
