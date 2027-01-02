// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"testing"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
)

// The code of a link to lines of a file is asked for on the route's own page, which uses the same middleware as the
// repository pages, and feeds get the link alone.
func TestFilePreviewRoute(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	var branch api.Branch
	DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/repo1/branches/master"), http.StatusOK), &branch)
	link := setting.AppURL + "user2/repo1/src/commit/" + branch.Commit.ID + "/README.md#L1"
	preview := "/-/file-preview?link=" + url.QueryEscape(link)

	// a public repository, for anyone
	resp := MakeRequest(t, NewRequest(t, "GET", preview), http.StatusOK)
	assert.Contains(t, resp.Body.String(), `<div class="file-preview-box">`)

	t.Run("sign-in required", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Service.RequireSignInView, true)()
		resp := MakeRequest(t, NewRequest(t, "GET", preview), http.StatusSeeOther)
		assert.NotContains(t, resp.Body.String(), "file-preview-box")
		MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/src/commit/"+branch.Commit.ID+"/README.md"), http.StatusSeeOther)
		resp = loginUser(t, "user2").MakeRequest(t, NewRequest(t, "GET", preview), http.StatusOK)
		assert.Contains(t, resp.Body.String(), `<div class="file-preview-box">`)
	})

	t.Run("release feed", func(t *testing.T) {
		session := loginUser(t, "user2")
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/repo1/releases", &api.CreateReleaseOption{
			TagName: "preview-feed", Target: "master", Title: "With a link", Note: "See " + link + " for the start.",
		}).AddTokenAuth(token), http.StatusCreated)

		page := session.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/releases"), http.StatusOK).Body.String()
		assert.Contains(t, page, `class="file-preview-toggle`)
		for _, feed := range []string{"/user2/repo1/releases.rss", "/user2/repo1/releases.atom", "/user2/repo1.rss", "/user2.rss"} {
			body := session.MakeRequest(t, NewRequest(t, "GET", feed), http.StatusOK).Body.String()
			assert.NotContains(t, body, "file-preview-toggle", feed)
			assert.NotContains(t, body, "button", feed)
		}
		body := session.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/releases.rss"), http.StatusOK).Body.String()
		assert.Contains(t, body, "README.md", "the link itself")
	})
}
