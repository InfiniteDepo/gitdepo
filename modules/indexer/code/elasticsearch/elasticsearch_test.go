// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package elasticsearch

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	inner_elasticsearch "forgejo.org/modules/indexer/internal/elasticsearch"

	"github.com/olivere/elastic/v7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIndexPos(t *testing.T) {
	startIdx, endIdx := indexPos("test index start and end", "start", "end")
	assert.Equal(t, 11, startIdx)
	assert.Equal(t, 24, endIdx)
}

// A document that Elasticsearch refuses (e.g. an ID over 512 bytes) fails the bulk request,
// so the indexed commit is not stored.
func TestSendBulkReportsFailedItems(t *testing.T) {
	respond := func(body string) *Indexer {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Elastic-Product", "Elasticsearch")
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(ts.Close)
		client, err := elastic.NewClient(elastic.SetURL(ts.URL), elastic.SetSniff(false), elastic.SetHealthcheck(false))
		require.NoError(t, err)
		inner := inner_elasticsearch.NewIndexer(ts.URL, "test", esRepoIndexerLatestVersion, defaultMapping)
		inner.Client = client
		return &Indexer{inner: inner, Indexer: inner}
	}
	reqs := []elastic.BulkableRequest{elastic.NewBulkDeleteRequest().Index("test").Id("a"), elastic.NewBulkDeleteRequest().Index("test").Id("b")}

	ok := respond(`{"took":1,"errors":false,"items":[{"delete":{"_id":"a","status":200}},{"delete":{"_id":"b","status":200}}]}`)
	require.NoError(t, ok.sendBulk(t.Context(), reqs))

	failed := respond(`{"took":1,"errors":true,"items":[{"delete":{"_id":"a","status":200}},{"delete":{"_id":"b","status":400,"error":{"type":"illegal_argument_exception","reason":"id is too long"}}}]}`)
	err := failed.sendBulk(t.Context(), reqs)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "id is too long")
}

// A repository filter longer than index.max_terms_count is split into terms queries that each stay within it.
func TestRepoIDsQuerySplit(t *testing.T) {
	ids := func(n int) []int64 {
		out := make([]int64, n)
		for i := range out {
			out[i] = int64(i + 1)
		}
		return out
	}
	termsOf := func(src any) [][]any {
		m := src.(map[string]any)
		if terms, ok := m["terms"]; ok {
			return [][]any{terms.(map[string]any)["repo_id"].([]any)}
		}
		b := m["bool"].(map[string]any)
		assert.Equal(t, "1", b["minimum_should_match"])
		var out [][]any
		for _, c := range b["should"].([]any) {
			out = append(out, c.(map[string]any)["terms"].(map[string]any)["repo_id"].([]any))
		}
		return out
	}

	for _, n := range []int{1, maxTermsCount, maxTermsCount + 1, 2*maxTermsCount + 5} {
		src, err := repoIDsQuery(ids(n)).Source()
		require.NoError(t, err)
		clauses := termsOf(src)
		assert.Len(t, clauses, (n+maxTermsCount-1)/maxTermsCount, n)
		total, next := 0, int64(1)
		for _, c := range clauses {
			assert.LessOrEqual(t, len(c), maxTermsCount)
			for _, v := range c {
				assert.Equal(t, next, v, "every ID once, in order")
				next++
			}
			total += len(c)
		}
		assert.Equal(t, n, total)
	}
}

// Delete refreshes the index first, so documents of a bulk sent just before are deleted too, and a delete-by-query
// answer with failures is an error, so the repo's ledger row stays and the queue retries.
func TestDeleteRefreshesAndReportsFailures(t *testing.T) {
	var paths []string
	deleteBody := `{"took":1,"timed_out":false,"deleted":2,"failures":[]}`
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		if strings.HasSuffix(r.URL.Path, "/_delete_by_query") {
			_, _ = w.Write([]byte(deleteBody))
			return
		}
		_, _ = w.Write([]byte(`{"_shards":{"total":1,"successful":1,"failed":0}}`))
	}))
	defer ts.Close()
	client, err := elastic.NewClient(elastic.SetURL(ts.URL), elastic.SetSniff(false), elastic.SetHealthcheck(false))
	require.NoError(t, err)
	inner := inner_elasticsearch.NewIndexer(ts.URL, "test", esRepoIndexerLatestVersion, defaultMapping)
	inner.Client = client
	b := &Indexer{inner: inner, Indexer: inner}

	require.NoError(t, b.Delete(t.Context(), 1))
	require.Len(t, paths, 2)
	assert.True(t, strings.HasSuffix(paths[0], "/_refresh"), paths[0])
	assert.True(t, strings.HasSuffix(paths[1], "/_delete_by_query"), paths[1])

	deleteBody = `{"took":1,"timed_out":false,"deleted":1,"failures":[{"index":"test","id":"x","cause":{"type":"version_conflict_engine_exception"},"status":409}]}`
	require.ErrorContains(t, b.Delete(t.Context(), 1), "1 failures")
}
