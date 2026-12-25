// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"strings"
	"testing"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/tests"

	"github.com/PuerkitoBio/goquery"
	"github.com/stretchr/testify/assert"
)

// breadcrumbs returns the links of a page's breadcrumbs and the link marked as the current page.
func breadcrumbs(t *testing.T, doc *HTMLDoc) (links []string, current string) {
	t.Helper()
	doc.Find("nav.shell-breadcrumbs li > a").Each(func(_ int, a *goquery.Selection) {
		href, _ := a.Attr("href")
		links = append(links, href)
		if v, _ := a.Attr("aria-current"); v == "page" {
			current = href
		}
	})
	return links, current
}

// The top bar of #73: search with the existing search pages, the work links in the user menu, skip link and
// shortcuts help.
func TestAppShellNavbar(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	session := loginUser(t, "user2")

	t.Run("signed in", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()
		doc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/explore/organizations"), http.StatusOK).Body)
		doc.AssertElement(t, `a.skip-link[href="#main-content"]`, true)
		doc.AssertElement(t, `#main-content`, true)
		doc.AssertElement(t, `#navbar form#navbar-search[action="/explore/repos"] input[name="q"][aria-keyshortcuts="/"]`, true)
		for _, href := range []string{"/explore/repos", "/issues", "/pulls", "/explore/users", "/explore/organizations"} {
			doc.AssertElement(t, `#navbar-search-scopes a[href="`+href+`"]`, true)
		}
		// the work links moved from the top bar into the user menu
		for _, href := range []string{"/issues", "/pulls", "/milestones"} {
			doc.AssertElement(t, `.navbar-left > a.item[href="`+href+`"]`, false)
			doc.AssertElement(t, `#nav-user-full-dropdown a[href="`+href+`"]`, true)
		}
		doc.AssertElement(t, `.navbar-left > a.item[href="/explore/repos"]`, true)
		doc.AssertElement(t, `#nav-user-full-dropdown button[commandfor="shortcuts-dialog"]`, true)
		doc.AssertElement(t, `dialog#shortcuts-dialog`, true)

		// the current work page is marked in the menu
		doc = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/pulls"), http.StatusOK).Body)
		doc.AssertElement(t, `#nav-user-full-dropdown a.active[aria-current="page"][href="/pulls"]`, true)
	})

	t.Run("search pages follow the settings", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()
		defer test.MockVariableValue(&setting.Service.Explore.DisableUsersPage, true)()
		defer test.MockVariableValue(&setting.Service.Explore.DisableOrganizationsPage, true)()
		defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
		defer test.MockVariableValue(&setting.Service.Explore.DisableCodePage, false)()
		doc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/explore/repos"), http.StatusOK).Body)
		doc.AssertElement(t, `#navbar-search-scopes a[href="/explore/users"]`, false)
		doc.AssertElement(t, `#navbar-search-scopes a[href="/explore/organizations"]`, false)
		doc.AssertElement(t, `#navbar-search-scopes a[href="/explore/code"]`, true)
	})

	t.Run("anonymous", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()
		doc := NewHTMLParser(t, MakeRequest(t, NewRequest(t, "GET", "/explore/repos"), http.StatusOK).Body)
		doc.AssertElement(t, `#navbar-search`, true)
		doc.AssertElement(t, `#navbar-search-scopes a[href="/issues"]`, false)
		doc.AssertElement(t, `#navbar-search-scopes a[href="/explore/repos"]`, true)
		doc.AssertElement(t, `dialog#shortcuts-dialog`, true)
	})
}

func TestAppShellBreadcrumbs(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	session := loginUser(t, "user2")
	get := func(t *testing.T, path string) *HTMLDoc {
		t.Helper()
		return NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", path), http.StatusOK).Body)
	}

	for _, c := range []struct {
		path    string
		links   []string
		current string
	}{
		{"/user2/repo1", []string{"/user2", "/user2/repo1"}, "/user2/repo1"},
		{"/user2/repo1/issues", []string{"/user2", "/user2/repo1", "/user2/repo1/issues"}, "/user2/repo1/issues"},
		{"/user2/repo1/issues/1", []string{"/user2", "/user2/repo1", "/user2/repo1/issues"}, "/user2/repo1/issues"},
		{"/user2/repo1/pulls", []string{"/user2", "/user2/repo1", "/user2/repo1/pulls"}, "/user2/repo1/pulls"},
		{"/user2/repo1/settings", []string{"/user2", "/user2/repo1", "/user2/repo1/settings"}, "/user2/repo1/settings"},
		{"/org/org3/members", []string{"/org3", "/org/org3/members"}, "/org/org3/members"},
		{"/org/org3/settings", []string{"/org3", "/org/org3/settings"}, "/org/org3/settings"},
		{"/user/settings", []string{"/user2", "/user/settings"}, "/user/settings"},
	} {
		t.Run(c.path, func(t *testing.T) {
			links, current := breadcrumbs(t, get(t, c.path))
			assert.Equal(t, c.links, links)
			assert.Equal(t, c.current, current)
		})
	}

	t.Run("organization home has none", func(t *testing.T) {
		get(t, "/org3").AssertElement(t, "nav.shell-breadcrumbs", false)
	})

	t.Run("site administration", func(t *testing.T) {
		admin := loginUser(t, "user1")
		doc := NewHTMLParser(t, admin.MakeRequest(t, NewRequest(t, "GET", "/admin/users"), http.StatusOK).Body)
		links, current := breadcrumbs(t, doc)
		assert.Equal(t, []string{"/admin"}, links)
		assert.Equal(t, "/admin", current)
	})

	t.Run("project", func(t *testing.T) {
		f := prepareRepoGroupWeb(t)
		// the repository text keeps the full path, the separators are text too
		doc := get(t, "/org3/proj/pub")
		links, current := breadcrumbs(t, doc)
		assert.Equal(t, []string{"/org3", "/org3/proj", "/org3/proj/pub"}, links)
		assert.Equal(t, f.pub.Link(), current)
		assert.Equal(t, "org3/proj/pub", strings.TrimSpace(doc.Find(".repo-header nav.shell-breadcrumbs").Text()))

		links, current = breadcrumbs(t, get(t, "/org3/proj/pub/issues"))
		assert.Equal(t, []string{"/org3", "/org3/proj", "/org3/proj/pub", "/org3/proj/pub/issues"}, links)
		assert.Equal(t, "/org3/proj/pub/issues", current)

		links, current = breadcrumbs(t, get(t, "/org3/proj"))
		assert.Equal(t, []string{"/org3", "/org3/proj"}, links)
		assert.Equal(t, "/org3/proj", current)

		doc = get(t, "/org3/proj/-/settings")
		links, current = breadcrumbs(t, doc)
		assert.Equal(t, []string{"/org3", "/org3/proj"}, links)
		assert.Empty(t, current)
		doc.AssertElement(t, `nav.shell-breadcrumbs span[aria-current="page"]`, true)
	})
}
