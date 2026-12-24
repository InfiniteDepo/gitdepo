// Copyright 2017 The Gitea Authors. All rights reserved.
// Copyright 2025 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/translation"
	migrations_allowlist "forgejo.org/services/migrations/allowlist"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testRepoMigrate(t testing.TB, session *TestSession, cloneAddr, repoName string, service structs.GitServiceType) *httptest.ResponseRecorder {
	req := NewRequest(t, "GET", fmt.Sprintf("/repo/migrate?service_type=%d", service)) // render plain git migration page
	resp := session.MakeRequest(t, req, http.StatusOK)
	htmlDoc := NewHTMLParser(t, resp.Body)

	uid, exists := htmlDoc.doc.Find("#uid").Attr("value")
	assert.True(t, exists, "The template has changed")

	req = NewRequestWithValues(t, "POST", "/repo/migrate", map[string]string{
		"clone_addr": cloneAddr,
		"uid":        uid,
		"repo_name":  repoName,
		"service":    fmt.Sprintf("%d", service),
	})
	resp = session.MakeRequest(t, req, http.StatusSeeOther)

	return resp
}

// allowMigrationsFrom lets migrations reach only the host name given (the test server), also over http, until the test ends.
func allowMigrationsFrom(t *testing.T, host string) {
	t.Helper()
	prevDomains, prevUnencrypted := setting.Migrations.AllowedDomains, setting.Migrations.AllowUnencrypted
	setting.Migrations.AllowedDomains, setting.Migrations.AllowUnencrypted = host, true
	require.NoError(t, migrations_allowlist.Init())
	t.Cleanup(func() {
		setting.Migrations.AllowedDomains, setting.Migrations.AllowUnencrypted = prevDomains, prevUnencrypted
		require.NoError(t, migrations_allowlist.Init())
	})
}

func TestRepoMigrate(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		allowMigrationsFrom(t, u.Hostname())
		cloneAddr := u.JoinPath("user2/repo1.git").String()
		session := loginUser(t, "user2")
		for _, s := range []struct {
			testName  string
			cloneAddr string
			repoName  string
			service   structs.GitServiceType
		}{
			{"TestMigrateGithub", cloneAddr, "git", structs.PlainGitService},
			{"TestMigrateGithub", cloneAddr, "github", structs.GithubService},
		} {
			t.Run(s.testName, func(t *testing.T) {
				testRepoMigrate(t, session, s.cloneAddr, s.repoName, s.service)
			})
		}
	})
}

func TestRepoMigrateCredentials(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	session := loginUser(t, "user2")
	cloneAddr := "https://:TOKEN@example.com/example/example.git"

	t.Run("Web route", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()

		resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", "/repo/migrate?service_type=1", map[string]string{
			"clone_addr": cloneAddr,
			"uid":        "2",
			"repo_name":  "example",
			"service":    "1",
		}), http.StatusOK)

		htmlDoc := NewHTMLParser(t, resp.Body)
		assert.Contains(t,
			htmlDoc.doc.Find(".ui.negative.message").Text(),
			translation.NewLocale("en-US").Tr("migrate.form.error.url_credentials"),
		)
	})

	t.Run("API route", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()

		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
		resp := MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/migrate", &structs.MigrateRepoOptions{
			CloneAddr:   cloneAddr,
			RepoOwnerID: 2,
			RepoName:    "example",
		}).AddTokenAuth(token), http.StatusUnprocessableEntity)

		var respBody map[string]any
		DecodeJSON(t, resp, &respBody)

		assert.Equal(t, "The URL contains credentials.", respBody["message"])
	})
}
