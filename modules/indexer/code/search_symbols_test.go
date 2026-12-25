// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package code

import (
	"testing"

	"forgejo.org/models/db"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type symbolRecorder struct {
	searchRecorder
}

func (s *symbolRecorder) SupportsSymbols() bool { return true }

// The symbol mode needs an indexer with symbols, takes identifiers only, and a short name only over a few
// repositories.
func TestPerformSearchSymbols(t *testing.T) {
	page := &db.ListOptions{Page: 1, PageSize: 10}

	useIndexer(t, &searchRecorder{Indexer: internal.NewDummyIndexer()})
	require.ErrorIs(t, search(&SearchOptions{Keyword: "Store", Mode: SearchModeSymbol, Paginator: page}), ErrSymbolsNotSupported)
	assert.False(t, SupportsSymbols())

	rec := &symbolRecorder{searchRecorder{Indexer: internal.NewDummyIndexer()}}
	useIndexer(t, rec)
	assert.True(t, SupportsSymbols())
	for _, name := range []string{"Store", "_x", "$el", "Größe", "a1"} {
		require.NoError(t, search(&SearchOptions{Keyword: name, Mode: SearchModeSymbol, Paginator: page}), name)
		assert.Equal(t, SearchModeSymbol, rec.opts.Mode)
		assert.Nil(t, rec.opts.Query, "a symbol name is never parsed as a query")
		assert.Equal(t, name, rec.opts.Keyword)
	}
	for _, name := range []string{"a.b", "1a", "a b", ".*", "a\n", "Store$|x", "foo lang:go", "lang:go", "repo:a"} {
		require.ErrorIs(t, search(&SearchOptions{Keyword: name, Mode: SearchModeSymbol, Paginator: page}), ErrInvalidSymbol, name)
	}

	many := make([]int64, MaxRegexRepos+1)
	for i := range many {
		many[i] = int64(i + 1)
	}
	require.ErrorIs(t, search(&SearchOptions{RepoIDs: many, Keyword: "ab", Mode: SearchModeSymbol, Paginator: page}), ErrSymbolTooShort)
	require.NoError(t, search(&SearchOptions{RepoIDs: many, Keyword: "abc", Mode: SearchModeSymbol, Paginator: page}))
	require.NoError(t, search(&SearchOptions{RepoIDs: many[:MaxRegexRepos], Keyword: "ab", Mode: SearchModeSymbol, Paginator: page}))
}

// Both index sets of zoekt search pods search symbols, and pods of another indexer type don't.
func TestIndexSetsSupportSymbols(t *testing.T) {
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, []string{"http://blue.invalid"})()
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPodsGreen, []string{"http://green.invalid"})()
	defer test.MockVariableValue(&setting.Indexer.RepoType, "zoekt")()
	sets := configuredSets()
	require.Len(t, sets, 2)
	for _, s := range sets {
		assert.True(t, s.indexer().SupportsSymbols(), s.name)
	}
	assert.True(t, SupportsSymbols())

	defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, []string{"http://blue2.invalid"})()
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPodsGreen, []string{"http://green2.invalid"})()
	defer test.MockVariableValue(&setting.Indexer.RepoType, "bleve")()
	for _, s := range configuredSets() {
		assert.False(t, s.indexer().SupportsSymbols(), s.name)
	}
	assert.False(t, SupportsSymbols())
}
