// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build unix && !openbsd

package code

import (
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"forgejo.org/models/db"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/indexer/code/bleve"
	"forgejo.org/modules/indexer/code/codequery"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/indexer/code/zoekt"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// queryFiles pushes the files the query tests search to user2/repo1 and user2/repo2.
func queryFiles(t *testing.T) {
	pushFiles(t, 1, "", map[string]string{
		"q.go": "package main\n\n// qmarker Alpha\n", "q_test.go": "// qmarker beta\n", "q.md": "qmarker gamma\n",
	})
	pushFiles(t, 2, "", map[string]string{"r.go": "// qmarker delta\n"})
}

type queryAnswer struct {
	files  []string
	repos  []SearchResultRepo
	report *SearchReport
}

func searchQuery(t *testing.T, keyword string, ids ...int64) (queryAnswer, error) {
	t.Helper()
	report := &SearchReport{CountFacets: true}
	_, res, _, err := PerformSearch(t.Context(), &SearchOptions{
		RepoIDs: ids, Keyword: keyword, Mode: SearchModeExact, Report: report, Paginator: &db.ListOptions{Page: 1, PageSize: 20},
	})
	var a queryAnswer
	for _, r := range res {
		a.files = append(a.files, r.Filename)
	}
	slices.Sort(a.files)
	for _, r := range report.Repos {
		a.repos = append(a.repos, *r)
	}
	a.report = report
	return a, err
}

func files(t *testing.T, keyword string, ids ...int64) []string {
	t.Helper()
	a, err := searchQuery(t, keyword, ids...)
	require.NoError(t, err, keyword)
	return a.files
}

// zoekt searches the whole query; repo: only narrows the searched set.
func TestQueryZoekt(t *testing.T) {
	unittest.PrepareTestEnv(t)
	idx := zoekt.NewIndexer(t.TempDir())
	if _, err := idx.Init(t.Context()); err != nil {
		t.Skipf("zoekt is not available: %v", err)
	}
	defer idx.Close()
	useIndexer(t, idx)
	queryFiles(t)
	require.NoError(t, index(git.DefaultContext, idx, 1, false))
	require.NoError(t, index(git.DefaultContext, idx, 2, false))
	require.Eventually(t, func() bool { // the shards are picked up asynchronously
		a, err := searchQuery(t, "qmarker", 1, 2)
		return err == nil && len(a.files) == 4
	}, 5*time.Second, 50*time.Millisecond)

	a, err := searchQuery(t, "qmarker", 1, 2)
	require.NoError(t, err)
	assert.Equal(t, []SearchResultRepo{{RepoID: 1, Count: 3}, {RepoID: 2, Count: 1}}, a.repos)
	assert.Empty(t, a.report.Ignored)

	assert.Equal(t, []string{"q.go", "q.md", "q_test.go"}, files(t, "qmarker repo:^user2/repo1$", 1, 2))
	assert.Equal(t, []string{"r.go"}, files(t, "qmarker -repo:repo1$", 1, 2))
	assert.Equal(t, []string{"r.go"}, files(t, "qmarker repo:USER2/REPO2", 1, 2), "repo: ignores case")
	assert.Empty(t, files(t, "qmarker repo:^user2/repo2$", 1), "repo: never widens the set")
	assert.Empty(t, files(t, "qmarker repo:nothing", 1, 2))
	assert.Equal(t, []string{"q.go", "r.go"}, files(t, `qmarker file:\.go$ -file:_test`, 1, 2))
	assert.Equal(t, []string{"q.go", "q_test.go", "r.go"}, files(t, `qmarker path:\.GO$`, 1, 2), "file: ignores case")
	assert.Equal(t, []string{"q.md"}, files(t, "qmarker lang:markdown", 1, 2))
	assert.Equal(t, []string{"q.go", "q.md", "r.go"}, files(t, "qmarker lang:go lang:md -file:test", 1, 2))
	assert.Equal(t, []string{"q.go", "q_test.go", "r.go"}, files(t, "qmarker NOT gamma", 1, 2))
	assert.Equal(t, []string{"q.go", "r.go"}, files(t, "alpha OR delta", 1, 2))
	assert.Equal(t, []string{"q.go"}, files(t, "(alpha OR beta) AND package", 1, 2))
	assert.Equal(t, []string{"q.go"}, files(t, "alpha", 1, 2), "a lowercase literal ignores case")
	assert.Empty(t, files(t, "ALPHA", 1, 2), "a literal with an uppercase letter matches case")
	assert.Empty(t, files(t, "alpha case:yes", 1, 2))
	assert.Equal(t, []string{"q.go"}, files(t, "ALPHA case:no", 1, 2))
	assert.Equal(t, []string{"r.go"}, files(t, `/qm.rker\s+d/`, 1, 2))
	assert.Equal(t, []string{"q.go"}, files(t, `/ALPHA/`, 1, 2), "a regex ignores case")
	assert.Equal(t, []string{"q.go", "q.md"}, files(t, `"qmarker Alpha" OR "qmarker gamma"`, 1, 2))

	// the counts cover every match, not only the files up to the page shown
	report := &SearchReport{CountFacets: true}
	total, res, langs, err := PerformSearch(t.Context(), &SearchOptions{
		RepoIDs: []int64{1, 2}, Keyword: "qmarker", Report: report, Paginator: &db.ListOptions{Page: 2, PageSize: 1},
	})
	require.NoError(t, err)
	assert.Equal(t, 4, total)
	assert.Len(t, res, 1)
	counts := map[string]int{}
	for _, l := range langs {
		counts[l.Language] = l.Count
	}
	assert.Equal(t, map[string]int{"Go": 3, "Markdown": 1}, counts)
	assert.Equal(t, []*SearchResultRepo{{RepoID: 1, Count: 3}, {RepoID: 2, Count: 1}}, report.Repos)
	assert.False(t, report.Partial, "every matching file is counted")

	// type:file matches the path and shows no lines
	report = &SearchReport{}
	_, res, _, err = PerformSearch(t.Context(), &SearchOptions{
		RepoIDs: []int64{1, 2}, Keyword: "q_test type:file", Report: report, Paginator: &db.ListOptions{Page: 1, PageSize: 20},
	})
	require.NoError(t, err)
	require.Len(t, res, 1)
	assert.Equal(t, "q_test.go", res[0].Filename)
	assert.Empty(t, res[0].Lines)
	assert.Equal(t, []string{"q.go", "q.md", "q_test.go", "r.go"}, files(t, `/^[qr][._]/ type:file`, 1, 2))

	// the regex guards count the set the repo: filters leave
	_, err = searchQuery(t, "/q.r/", repoIDs(MaxRegexRepos+1)...)
	require.ErrorIs(t, err, ErrRegexTooBroad)
	_, err = searchQuery(t, "/q.r/ repo:^user2/", repoIDs(MaxRegexRepos+1)...)
	require.NoError(t, err)
	_, err = searchQuery(t, "qmarker OR /q.r/", repoIDs(MaxRegexRepos+1)...)
	require.ErrorIs(t, err, ErrRegexTooBroad, "every regex of the query is checked")

	_, err = searchQuery(t, "qmarker type:symbol", 1)
	require.ErrorIs(t, err, ErrInvalidQuery)

	// a filter beside OR applies to the whole query, and exact mode reads malformed quotes and slashes as code
	assert.Equal(t, []string{"q.go", "r.go"}, files(t, "alpha OR delta lang:go", 1, 2))
	assert.Equal(t, []string{"r.go"}, files(t, "alpha OR delta repo:repo2", 1, 2))
	assert.Empty(t, files(t, `"qmarker";`, 1, 2))
	assert.Empty(t, files(t, "/* qmarker */", 1, 2))

	// a default branch has no name in the index: branch: searches one repository
	_, err = searchQuery(t, "qmarker branch:master", 1, 2)
	require.ErrorIs(t, err, ErrInvalidQuery)
	require.ErrorContains(t, err, "branch: searches one repository")
	assert.Equal(t, []string{"r.go"}, files(t, "qmarker branch:master repo:^user2/repo2$", 1, 2))
}

// repo: with a literal reads the repositories holding it in one query, unless there are more than narrowRows of them
// (then, and for few IDs or short literals, every ID is read); the result is always the one of reading every ID.
func TestNarrowRepos(t *testing.T) {
	unittest.PrepareTestEnv(t)
	var all []int64
	require.NoError(t, db.GetEngine(t.Context()).Table("repository").Asc("id").Cols("id").Find(&all))
	defer test.MockVariableValue(&narrowBatch, 5)() // the fixtures are more than a batch
	for _, rows := range []int{narrowRows, 1} {     // 1: every literal query hits the cap and falls back
		t.Run(strconv.Itoa(rows), func(t *testing.T) {
			defer test.MockVariableValue(&narrowRows, rows)()
			for _, c := range []struct {
				filters string
				want    []int64
			}{
				{"repo:^user2/repo1$", []int64{1}},
				{"repo:USER2/REPO1$", []int64{1}}, // any case
				{"repo:repo1", nil},
				{"repo:^org3/ -repo:repo5", nil},
				{"-repo:^user2/", nil},
				{"repo:^user2/repo[12]$ repo:^org3/repo3$", []int64{1, 2, 3}},
				{"repo:^nobody/", []int64{}},
				{"-repo:e", nil}, // a short literal: every ID is read
			} {
				q, err := codequery.Parse("x "+c.filters, codequery.Phrase)
				require.NoError(t, err)
				got, err := narrowRepos(t.Context(), all, q)
				require.NoError(t, err)

				// the same filters without a literal (`|\b\B` never matches): every ID is read
				scan := &codequery.Query{}
				for _, e := range q.Repos {
					scan.Repos = append(scan.Repos, "(?:"+e+`)|\b\B`)
				}
				for _, e := range q.NotRepos {
					scan.NotRepos = append(scan.NotRepos, "(?:"+e+`)|\b\B`)
				}
				for _, e := range append(slices.Clone(scan.Repos), scan.NotRepos...) {
					require.Empty(t, nameLiteral(e), e)
				}
				want, err := narrowRepos(t.Context(), all, scan)
				require.NoError(t, err)
				assert.Equal(t, want, got, c.filters)
				if c.want != nil {
					assert.Equal(t, c.want, got, c.filters)
				}
				assert.Subset(t, all, got, "never widens the set")
			}
		})
	}
	assert.Empty(t, nameLiteral(`(a|b)`))
	assert.Equal(t, "repository", nameLiteral(`^org3/repository\d+$`), "the longest part")
	assert.Empty(t, nameLiteral(`\x{212A}`), "beyond ASCII")
	assert.Equal(t, "ab", nameLiteral(`^ab/@12345/c$`), "no column holds @<id>")
	assert.Empty(t, nameLiteral(`@12`))
}

// An indexer without query support searches the plain terms and the first language, and reports the rest.
func TestQueryFallback(t *testing.T) {
	unittest.PrepareTestEnv(t)
	idx := bleve.NewIndexer(t.TempDir())
	_, err := idx.Init(t.Context())
	require.NoError(t, err)
	defer idx.Close()
	useIndexer(t, idx)
	queryFiles(t)
	require.NoError(t, index(git.DefaultContext, idx, 1, false))
	require.NoError(t, index(git.DefaultContext, idx, 2, false))

	a, err := searchQuery(t, "qmarker repo:repo2", 1, 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"r.go"}, a.files, "repo: narrows every indexer")
	assert.Empty(t, a.report.Ignored)
	assert.Nil(t, a.repos, "bleve counts no repositories")

	a, err = searchQuery(t, `gamma NOT alpha file:\.md -file:x case:yes type:file`, 1, 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"-file:", "AND", "NOT", "case:", "file:", "type:file"}, a.report.Ignored)
	assert.Equal(t, []string{"q.md"}, a.files)

	a, err = searchQuery(t, "qmarker lang:Markdown lang:Go", 1, 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"lang:"}, a.report.Ignored)
	assert.Equal(t, []string{"q.md"}, a.files)

	a, err = searchQuery(t, "alpha OR delta", 1, 2)
	require.NoError(t, err)
	assert.Empty(t, a.report.Ignored, "OR is a union search")
	assert.Equal(t, []string{"q.go", "r.go"}, a.files)

	_, err = searchQuery(t, "/qm.rker/", 1, 2)
	require.ErrorIs(t, err, ErrInvalidQuery)
}

// The search pods get the parsed query and count the repositories.
func TestQuerySearchPods(t *testing.T) {
	unittest.PrepareTestEnv(t)
	var urls []string
	for range 2 {
		idx := zoekt.NewIndexer(t.TempDir())
		if _, err := idx.Init(t.Context()); err != nil {
			t.Skipf("zoekt is not available: %v", err)
		}
		t.Cleanup(idx.Close)
		srv := httptest.NewServer(PodHandler(idx))
		t.Cleanup(srv.Close)
		urls = append(urls, srv.URL)
	}
	t.Cleanup(test.MockVariableValue(&setting.Indexer.RepoType, "zoekt"))
	t.Cleanup(test.MockVariableValue(&setting.Indexer.RepoSearchPods, urls))
	p, ok := currentIndexer().(*searchPods)
	require.True(t, ok)
	queryFiles(t)
	require.NoError(t, p.indexOnPod(t.Context(), "", 1, false))
	require.NoError(t, p.indexOnPod(t.Context(), "", 2, false))

	var a queryAnswer
	require.Eventually(t, func() bool {
		var err error
		a, err = searchQuery(t, `qmarker file:\.go$`, 1, 2)
		return err == nil && len(a.files) == 3
	}, 5*time.Second, 50*time.Millisecond)
	assert.Equal(t, []string{"q.go", "q_test.go", "r.go"}, a.files)
	assert.Equal(t, []SearchResultRepo{{RepoID: 1, Count: 2}, {RepoID: 2, Count: 1}}, a.repos)
	assert.Empty(t, a.report.Ignored)
}

var _ internal.RegexSearcher = (*zoekt.Indexer)(nil)
