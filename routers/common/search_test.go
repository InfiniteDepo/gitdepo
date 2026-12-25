// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package common

import (
	"net/url"
	"testing"

	repo_model "forgejo.org/models/repo"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// facets runs CodeSearchFacets for the query q and returns the facets by name.
func facets(t *testing.T, q string, report *code_indexer.SearchReport) (map[string]*CodeFacet, map[string]any) {
	t.Helper()
	ctx, _ := contexttest.MockContext(t, "/explore/code")
	ctx.Data["Keyword"] = q
	langs := []*code_indexer.SearchResultLanguages{{Language: "Go", Count: 2}, {Language: "Markdown", Count: 1}, {Language: "Plain Text", Count: 1}}
	repos := map[int64]*repo_model.Repository{1: {ID: 1, OwnerName: "user2", Name: "repo1"}, 2: {ID: 2, OwnerName: "org3", Name: "repo5"}}
	if report == nil {
		report = &code_indexer.SearchReport{}
	}
	report.Repos = []*code_indexer.SearchResultRepo{{RepoID: 1, Count: 3}, {RepoID: 2, Count: 1}}
	CodeSearchFacets(ctx, langs, report, repos)
	out := map[string]*CodeFacet{}
	for _, key := range []string{"CodeSearchLanguages", "CodeSearchRepos"} {
		for _, f := range ctx.Data[key].([]*CodeFacet) {
			out[f.Name] = f
		}
	}
	return out, ctx.Data
}

func query(t *testing.T, f *CodeFacet) string {
	t.Helper()
	v, err := url.ParseQuery(f.Link[1:])
	require.NoError(t, err)
	return v.Get("q")
}

// A facet replaces the query's filter of its kind, or removes it when it is the active one; the filters are
// compared by language name and without case.
func TestCodeSearchFacetsLinks(t *testing.T) {
	f, _ := facets(t, "x", nil)
	assert.Equal(t, "x lang:Go", query(t, f["Go"]))
	assert.Equal(t, `x lang:"Plain Text"`, query(t, f["Plain Text"]))
	assert.Equal(t, `x repo:^user2/repo1$`, query(t, f["user2/repo1"]))
	assert.False(t, f["Go"].Active)

	f, _ = facets(t, "x lang:golang", nil)
	assert.True(t, f["Go"].Active, "lang:golang is Go")
	assert.Equal(t, "x", query(t, f["Go"]))
	assert.Equal(t, "x lang:Markdown", query(t, f["Markdown"]), "another language replaces the filter")

	f, _ = facets(t, `x LANGUAGE:"plain text" repo:^USER2/repo1$`, nil)
	assert.True(t, f["Plain Text"].Active)
	assert.True(t, f["user2/repo1"].Active, "repo: is compared without case")
	assert.Equal(t, "x repo:^USER2/repo1$", query(t, f["Plain Text"]))
	assert.Equal(t, `x LANGUAGE:"plain text" repo:^org3/repo5$`, query(t, f["org3/repo5"]))
	assert.Equal(t, `x LANGUAGE:"plain text"`, query(t, f["user2/repo1"]))

	f, _ = facets(t, `"a repo:x lang:go" foo`, nil)
	assert.False(t, f["Go"].Active, "a quoted literal holds no filter")
	assert.Equal(t, `"a repo:x lang:go" foo lang:Go`, query(t, f["Go"]))
	assert.Equal(t, `"a repo:x lang:go" foo repo:^user2/repo1$`, query(t, f["user2/repo1"]))

	f, _ = facets(t, "a OR b -repo:fork", nil)
	assert.Equal(t, "a OR b -repo:fork lang:Go", query(t, f["Go"]), "-repo: stays, and a filter beside OR is valid")
}

// Counts of only the first files of more matches say so on the page.
func TestCodeSearchFacetsPartial(t *testing.T) {
	for _, partial := range []bool{false, true} {
		_, data := facets(t, "x", &code_indexer.SearchReport{Partial: partial})
		if partial {
			assert.Equal(t, code_indexer.MaxSearchWindow, data["CodeSearchCountsPartial"])
		} else {
			assert.NotContains(t, data, "CodeSearchCountsPartial")
		}
	}
}
