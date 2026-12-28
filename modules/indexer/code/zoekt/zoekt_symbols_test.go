// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build unix && !openbsd

package zoekt

import (
	"testing"
	"time"

	"forgejo.org/models/db"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/indexer/code/symbols"

	"github.com/sourcegraph/zoekt"
	"github.com/sourcegraph/zoekt/index"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The symbols of a document reach the shard: a symbol search finds the definitions of a name, exactly and
// case-sensitively, and never a use of it.
func TestSymbolSearch(t *testing.T) {
	dir := t.TempDir()
	const repoID = 7
	idx := NewIndexer(dir) // before the shard: Init clears a directory without its metadata
	_, err := idx.Init(t.Context())
	require.NoError(t, err)
	defer idx.Close()

	opts := zoektOptions(dir, repoID, []zoekt.RepositoryBranch{{Name: "HEAD", Version: "abc"}}, false)
	assert.True(t, opts.DisableCTags)
	builder, err := index.NewBuilder(opts)
	require.NoError(t, err)
	budget := symbols.NewBudget()
	for name, content := range map[string]string{
		"store.go":  "package store\n\ntype Store struct{}\n\nfunc (s *Store) Get() {}\n\nfunc StoreAll() { Get() }\n",
		"app.py":    "class Store:\n    def get(self):\n        return Store()\n",
		"Main.java": "public class Main {\n    void Get() {}\n}\n",
		"lib.ts":    "export function get() { return new Store(); }\n",
	} {
		require.NoError(t, builder.Add(newDocument(name, []byte(content), []string{"HEAD"}, budget)))
	}
	require.NoError(t, builder.Finish())

	find := func(name string, repoIDs ...int64) []string {
		_, res, _, err := idx.Search(t.Context(), &internal.SearchOptions{
			RepoIDs: repoIDs, Keyword: name, Mode: internal.CodeSearchModeSymbol, Paginator: &db.ListOptions{Page: 1, PageSize: 10},
		})
		require.NoError(t, err)
		var out []string
		for _, r := range res {
			for _, m := range r.Matches {
				out = append(out, r.Filename+":"+r.Content[m.Start:m.End])
			}
		}
		return out
	}
	require.Eventually(t, func() bool { return len(find("Store", repoID)) > 0 }, 5*time.Second, 50*time.Millisecond)

	assert.ElementsMatch(t, []string{"store.go:Store", "app.py:Store"}, find("Store", repoID))
	assert.ElementsMatch(t, []string{"store.go:Get", "Main.java:Get"}, find("Get", repoID))
	assert.ElementsMatch(t, []string{"app.py:get", "lib.ts:get"}, find("get", repoID))
	assert.Empty(t, find("Sto", repoID), "a prefix is no definition")
	assert.Empty(t, find("Store", repoID+1), "another repository")
}
