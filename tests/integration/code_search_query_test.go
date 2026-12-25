// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build unix && !openbsd

package integration

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/indexer/code/zoekt"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/routers"
	"forgejo.org/services/codesearch"
	"forgejo.org/tests"

	"github.com/PuerkitoBio/goquery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The query language never widens what a searcher may read: repo: only narrows the readable set, so naming a
// private repository answers exactly like naming one that doesn't exist, in the results, the total, the language
// and the repository counts, on the pages and in the API. zoekt (here on two search pods) counts repositories.
func TestCodeSearchQuery(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
	codesearch.ReadableCache.Purge()
	t.Cleanup(codesearch.ReadableCache.Purge)

	var pods []string
	for range 2 {
		idx := zoekt.NewIndexer(t.TempDir())
		if _, err := idx.Init(t.Context()); err != nil {
			t.Skipf("zoekt is not available: %v", err)
		}
		t.Cleanup(idx.Close)
		srv := httptest.NewServer(code_indexer.PodHandler(idx))
		t.Cleanup(srv.Close)
		pods = append(pods, srv.URL)
	}
	defer test.MockVariableValue(&setting.Indexer.RepoType, "zoekt")()
	defer test.MockVariableValue(&setting.Indexer.RepoSearchPods, pods)()
	defer test.MockVariableValue(&testWebRoutes, routers.NormalRoutes())()

	// repo1: user2, public. repo2: user2, private. repo4: user5, public, user29 (restricted) is a collaborator.
	// repo5: org3, made public here.
	_, err := db.Exec(db.DefaultContext, "UPDATE repository SET is_private = ? WHERE id = 5", false)
	require.NoError(t, err)
	for _, id := range []int64{1, 2, 4, 5} {
		addLeakMarker(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: id}))
	}

	type answer struct {
		ids, facets  []int64
		total, langs int
	}
	search := func(t *testing.T, doerID int64, q string) answer {
		t.Helper()
		var doer *user_model.User
		if doerID != 0 {
			doer = unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: doerID})
		}
		report := &code_indexer.SearchReport{CountFacets: true}
		total, results, langs, repos, err := codesearch.Search(t.Context(), doer, 0, nil, &code_indexer.SearchOptions{
			Keyword: q, Mode: code_indexer.SearchModeExact, Report: report, Paginator: &db.ListOptions{Page: 1, PageSize: 50},
		})
		require.NoError(t, err)
		a := answer{total: total}
		for _, r := range results {
			require.Contains(t, repos, r.RepoID)
			a.ids = append(a.ids, r.RepoID)
		}
		slices.Sort(a.ids)
		for _, l := range langs {
			a.langs += l.Count
		}
		for _, r := range report.Repos {
			require.Contains(t, repos, r.RepoID)
			a.facets = append(a.facets, r.RepoID)
		}
		slices.Sort(a.facets)
		assert.Empty(t, report.Ignored)
		return a
	}
	require.Eventually(t, func() bool { // the pods pick their shards up asynchronously
		return len(search(t, 2, leakMarker).ids) == 4
	}, 10*time.Second, 100*time.Millisecond)

	none := answer{}
	for _, c := range []struct {
		name       string
		doer       int64
		all        []int64
		readsRepo2 bool
	}{
		{"anonymous", 0, []int64{1, 4, 5}, false},
		{"restricted", 29, []int64{4}, false},
		{"other user", 15, []int64{1, 4, 5}, false},
		{"owner", 2, []int64{1, 2, 4, 5}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			all := search(t, c.doer, leakMarker)
			assert.Equal(t, answer{ids: c.all, facets: c.all, total: len(c.all), langs: len(c.all)}, all)

			named := search(t, c.doer, leakMarker+" repo:^user2/repo2$")
			missing := search(t, c.doer, leakMarker+" repo:^user2/nonexistent$")
			assert.Equal(t, none, missing)
			if c.readsRepo2 {
				assert.Equal(t, answer{ids: []int64{2}, facets: []int64{2}, total: 1, langs: 1}, named)
			} else {
				assert.Equal(t, missing, named, "a hidden repository answers like a missing one")
			}
			// a broad repo: matches only readable repositories, and -repo: only takes some away
			assert.Equal(t, search(t, c.doer, leakMarker+" repo:user2/").ids, readable(c.all, 1, 2))
			assert.Equal(t, search(t, c.doer, leakMarker+" -repo:^user2/repo1$").ids, readable(c.all, 2, 4, 5))
			assert.Equal(t, none, search(t, c.doer, leakMarker+" (repo2 OR repo4)"), "terms match the content, never a repository")
		})
	}

	// the pages: facets of readable repositories only, a click adds the filter, a second click removes it
	t.Run("web", func(t *testing.T) {
		page := func(t *testing.T, session *TestSession, path string) *HTMLDoc {
			t.Helper()
			req := NewRequest(t, "GET", path)
			if session == nil {
				return NewHTMLParser(t, MakeRequest(t, req, http.StatusOK).Body)
			}
			return NewHTMLParser(t, session.MakeRequest(t, req, http.StatusOK).Body)
		}
		texts := func(doc *HTMLDoc, selector string) []string {
			var out []string
			doc.Find(selector).Each(func(_ int, s *goquery.Selection) { out = append(out, s.Contents().Not(".detail").Text()) })
			for i := range out {
				out[i] = strings.Join(strings.Fields(out[i]), " ")
			}
			return out
		}
		doc := page(t, nil, "/explore/code?q="+url.QueryEscape(leakMarker))
		repos := texts(doc, ".code-search-repos a")
		slices.Sort(repos)
		assert.Equal(t, []string{"org3/repo5", "user2/repo1", "user5/repo4"}, repos)
		assert.Equal(t, 3, doc.Find(".repo-search-result").Length())
		assert.Zero(t, doc.Find(".code-search-counts-partial").Length(), "every matching file is counted")

		link, ok := doc.Find(`.code-search-repos a:contains("user2/repo1")`).Attr("href")
		require.True(t, ok)
		doc = page(t, nil, "/explore/code"+link)
		assert.Equal(t, 1, doc.Find(".repo-search-result").Length())
		assert.Equal(t, []string{"user2/repo1"}, texts(doc, ".code-search-repos a.primary"))
		link, ok = doc.Find(".code-search-repos a.primary").Attr("href")
		require.True(t, ok)
		assert.Equal(t, "?"+url.Values{"mode": {"exact"}, "q": {leakMarker}}.Encode(), link)

		lang, ok := doc.Find(".flex-text-block a.label").First().Attr("href")
		require.True(t, ok)
		assert.Contains(t, lang, url.QueryEscape("lang:Go"))

		// another repository replaces the filter, and the links of a query with OR lead to results
		doc = page(t, nil, "/explore/code?q="+url.QueryEscape(leakMarker+" repo:^user"))
		link, ok = doc.Find(`.code-search-repos a:contains("user5/repo4")`).Attr("href")
		require.True(t, ok)
		assert.Equal(t, "?"+url.Values{"mode": {"exact"}, "q": {leakMarker + " repo:^user5/repo4$"}}.Encode(), link)
		doc = page(t, nil, "/explore/code?q="+url.QueryEscape(leakMarker+" OR nothingelse"))
		link, ok = doc.Find(`.code-search-repos a:contains("user2/repo1")`).Attr("href")
		require.True(t, ok)
		doc = page(t, nil, "/explore/code"+link)
		assert.Zero(t, doc.Find(".ui.error.message").Length())
		assert.Equal(t, 1, doc.Find(".repo-search-result").Length())

		for _, q := range []string{" repo:^user2/repo2$", " repo:^user2/nonexistent$"} {
			doc = page(t, nil, "/explore/code?q="+url.QueryEscape(leakMarker+q))
			assert.Zero(t, doc.Find(".repo-search-result").Length(), q)
			assert.Zero(t, doc.Find(".code-search-repos").Length(), q)
		}
		doc = page(t, loginUser(t, "user2"), "/explore/code?q="+url.QueryEscape(leakMarker+" repo:^user2/repo2$"))
		assert.Equal(t, 1, doc.Find(".repo-search-result").Length())

		doc = page(t, nil, "/explore/code?q="+url.QueryEscape(leakMarker+" type:symbol"))
		assert.Contains(t, doc.Find(".ui.error.message").Text(), "type:symbol is not supported yet")
	})

	t.Run("API", func(t *testing.T) {
		get := func(q string) (string, string) {
			resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/search/code?q="+url.QueryEscape(q)), http.StatusOK)
			return resp.Body.String(), resp.Header().Get("X-Total-Count")
		}
		hiddenBody, hiddenTotal := get(leakMarker + " repo:^user2/repo2$")
		missingBody, missingTotal := get(leakMarker + " repo:^user2/nonexistent$")
		assert.Equal(t, "[]\n", missingBody)
		assert.Equal(t, missingBody, hiddenBody)
		assert.Equal(t, missingTotal, hiddenTotal)
		body, _ := get(leakMarker + " repo:user2/")
		assert.Contains(t, body, `"repository":"user2/repo1"`)
		assert.NotContains(t, body, "repo2")

		resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/search/code?q="+url.QueryEscape("a OR")), http.StatusUnprocessableEntity)
		assert.Contains(t, resp.Body.String(), "need a term")
	})
}

// bleve (the default indexer) searches what it can of a query and names the rest on the page and in the API.
func TestCodeSearchQueryIgnored(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
	defer test.MockVariableValue(&testWebRoutes, routers.NormalRoutes())()
	codesearch.ReadableCache.Purge()
	t.Cleanup(codesearch.ReadableCache.Purge)
	addLeakMarker(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1}))

	q := url.QueryEscape(leakMarker + ` NOT nothing file:\.go$ repo:user2/`)
	resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/repo1/search/code?q="+q), http.StatusOK)
	assert.Equal(t, "AND NOT file:", resp.Header().Get("X-Search-Ignored"))
	assert.Contains(t, resp.Body.String(), "leak657.go")
	resp = MakeRequest(t, NewRequest(t, "GET", "/api/v1/search/code?q="+q), http.StatusOK)
	assert.Equal(t, "AND NOT file:", resp.Header().Get("X-Search-Ignored"))

	doc := NewHTMLParser(t, MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/search?q="+q), http.StatusOK).Body)
	assert.Contains(t, doc.Find(".code-search-ignored").Text(), "AND NOT file:")
	assert.Equal(t, 1, doc.Find(".repo-search-result").Length())

	resp = MakeRequest(t, NewRequest(t, "GET", "/api/v1/search/code?q="+url.QueryEscape(leakMarker)), http.StatusOK)
	assert.Empty(t, resp.Header().Get("X-Search-Ignored"))
}

func readable(all []int64, ids ...int64) []int64 {
	var out []int64
	for _, id := range ids {
		if slices.Contains(all, id) {
			out = append(out, id)
		}
	}
	return out
}
