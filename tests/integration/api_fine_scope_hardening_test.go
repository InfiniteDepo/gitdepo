// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	actions_model "forgejo.org/models/actions"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/lfs"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fineScopeGrantToken returns an OAuth2 access token of user for a new application, granted scope.
func fineScopeGrantToken(t *testing.T, user *user_model.User, scope string) string {
	t.Helper()
	req := NewRequestWithJSON(t, "POST", "/api/v1/user/applications/oauth2", &api.CreateOAuth2ApplicationOptions{
		Name: "fine-scope-grant", RedirectURIs: []string{"a"}, ConfidentialClient: true,
	}).AddBasicAuth(user.Name)
	var app *api.OAuth2Application
	DecodeJSON(t, MakeRequest(t, req, http.StatusCreated), &app)
	require.NoError(t, db.Insert(db.DefaultContext, &auth_model.OAuth2Grant{ApplicationID: app.ID, UserID: user.ID, Scope: scope}))

	session := loginUser(t, user.Name)
	resp := session.MakeRequest(t, NewRequest(t, "GET",
		fmt.Sprintf("/login/oauth/authorize?client_id=%s&redirect_uri=a&response_type=code&state=thestate", app.ClientID)), http.StatusSeeOther)
	u, err := url.Parse(test.RedirectURL(resp))
	require.NoError(t, err)
	resp = session.MakeRequest(t, NewRequestWithValues(t, "POST", "/login/oauth/access_token", map[string]string{
		"grant_type": "authorization_code", "client_id": app.ClientID, "client_secret": app.ClientSecret,
		"redirect_uri": "a", "code": u.Query().Get("code"),
	}), http.StatusOK)
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	DecodeJSON(t, resp, &tok)
	require.NotEmpty(t, tok.AccessToken)
	return tok.AccessToken
}

// a grant that names only invalid API scopes holds nothing, on every path that takes its token
func TestOAuthGrantInvalidScopesOnly(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	setOAuth2AppPolicy(t, setting.OAuth2AppPolicyState{Mode: setting.OAuth2AppPolicyEveryone})
	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

	invalid := fineScopeGrantToken(t, user, "openid code:admin")
	code := fineScopeGrantToken(t, user, "openid code:write")
	pkg := fineScopeGrantToken(t, user, "openid package:read")

	basic := func(req *RequestWrapper, token string) *RequestWrapper {
		req.Request.SetBasicAuth(user.Name, token)
		return req
	}
	status := func(req *RequestWrapper) int {
		return MakeRequest(t, req, NoExpectedStatus).Code
	}
	refused := func(t *testing.T, code int) {
		t.Helper()
		assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, code)
	}

	t.Run("git HTTP", func(t *testing.T) {
		for _, service := range []string{"git-upload-pack", "git-receive-pack"} {
			path := "/user2/repo2.git/info/refs?service=" + service // a private repository
			assert.Equal(t, http.StatusOK, status(basic(NewRequest(t, "GET", path), code)), service)
			refused(t, status(basic(NewRequest(t, "GET", path), invalid)))
		}
	})

	t.Run("LFS batch", func(t *testing.T) {
		batch := func(token string) int {
			req := NewRequestWithJSON(t, "POST", "/user2/repo2.git/info/lfs/objects/batch", &lfs.BatchRequest{
				Operation: "download",
				Objects:   []lfs.Pointer{{Oid: "83de2e488b89a0aa1c97496b888120a28b0c1e15463a4adb8405578c540f36d4", Size: 6}},
			}).SetHeader("Accept", lfs.AcceptHeader).SetHeader("Content-Type", lfs.MediaType)
			return status(basic(req, token))
		}
		assert.Equal(t, http.StatusOK, batch(code))
		refused(t, batch(invalid))
	})

	t.Run("package tokens", func(t *testing.T) {
		const conan = "/api/packages/user2/conan/v1/users/authenticate"
		assert.Equal(t, http.StatusOK, status(basic(NewRequest(t, "GET", conan), pkg)))
		assert.Equal(t, http.StatusUnauthorized, status(basic(NewRequest(t, "GET", conan), invalid)))
		// the container registry login takes no OAuth2 token at all
		assert.Equal(t, http.StatusUnauthorized, status(basic(NewRequest(t, "GET", "/v2/token"), pkg)))
		assert.Equal(t, http.StatusUnauthorized, status(basic(NewRequest(t, "GET", "/v2/token"), invalid)))
	})

	t.Run("raw web download", func(t *testing.T) {
		const raw = "/user2/repo2/raw/branch/master/Home.md"
		assert.Equal(t, http.StatusOK, status(NewRequest(t, "GET", raw).AddTokenAuth(code)))
		refused(t, status(NewRequest(t, "GET", raw).AddTokenAuth(invalid)))
	})

	t.Run("API", func(t *testing.T) {
		const branches = "/api/v1/repos/user2/repo2/branches"
		assert.Equal(t, http.StatusOK, status(NewRequest(t, "GET", branches).AddTokenAuth(code)))
		refused(t, status(NewRequest(t, "GET", branches).AddTokenAuth(invalid)))
	})
}

// a registry login token carries the scope of the token it was made with
func TestPackageLoginTokenFineScopes(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	read := getUserToken(t, "user2", "package:read")
	write := getUserToken(t, "user2", "package:write")
	manage := getUserToken(t, "user2", "package:manage")
	login := func(path, token string) *RequestWrapper {
		req := NewRequest(t, "GET", path)
		req.Request.SetBasicAuth("user2", token)
		return req
	}
	status := func(method, path, bearer string) int {
		return MakeRequest(t, NewRequest(t, method, path).AddTokenAuth("Bearer "+bearer), NoExpectedStatus).Code
	}

	t.Run("container", func(t *testing.T) {
		jwt := func(token string) string {
			var res struct {
				Token string `json:"token"`
			}
			DecodeJSON(t, MakeRequest(t, login("/v2/token", token), http.StatusOK), &res)
			return res.Token
		}
		const uploads = "/v2/user2/fine-login/blobs/uploads"
		assert.Equal(t, http.StatusUnauthorized, status("POST", uploads, jwt(read)))
		assert.Equal(t, http.StatusAccepted, status("POST", uploads, jwt(write)))

		const manifest = "/v2/user2/fine-login/manifests/latest"
		assert.Equal(t, http.StatusUnauthorized, status("DELETE", manifest, jwt(write)))
		assert.Equal(t, http.StatusNotFound, status("DELETE", manifest, jwt(manage))) // past the scope: there is none
	})

	t.Run("a token without scopes", func(t *testing.T) {
		// such a token can't be created; a login token made from one would carry no scope claim, which reads as no limit
		empty := getUserToken(t, "user2", "package:read")
		_, err := db.GetEngine(t.Context()).Exec("UPDATE access_token SET scope = '' WHERE token_last_eight = ?", empty[len(empty)-8:])
		require.NoError(t, err)
		MakeRequest(t, login("/v2/token", empty), http.StatusUnauthorized)
		MakeRequest(t, login("/api/packages/user2/conan/v1/users/authenticate", empty), http.StatusUnauthorized)
		MakeRequest(t, login("/api/packages/user2/conan/v2/users/authenticate", empty), http.StatusUnauthorized)
	})

	t.Run("conan", func(t *testing.T) {
		jwt := func(token string) string {
			return MakeRequest(t, login("/api/packages/user2/conan/v1/users/authenticate", token), http.StatusOK).Body.String()
		}
		const recipe = "/api/packages/user2/conan/v1/conans/fine/1.0/forgejo/test"
		assert.Equal(t, http.StatusUnauthorized, status("DELETE", recipe, jwt(write)))
		assert.NotEqual(t, http.StatusUnauthorized, status("DELETE", recipe, jwt(manage)))
		const v2 = "/api/packages/user2/conan/v2/conans/fine/1.0/forgejo/test"
		assert.Equal(t, http.StatusUnauthorized, status("DELETE", v2, jwt(write)))
		assert.NotEqual(t, http.StatusUnauthorized, status("DELETE", v2, jwt(manage)))
	})
}

// web routes that take a token: each needs the scope of what it serves
func TestWebDownloadFineScopes(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	att, err := repo_model.GetAttachmentByUUID(t.Context(), "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a19")
	require.NoError(t, err)
	_, err = storage.Attachments.Save(att.RelativePath(), strings.NewReader("release asset"), -1)
	require.NoError(t, err)

	const (
		release = "/user2/repo1/releases/download/v1.1/"
		raw     = "/user2/repo1/raw/branch/master/README.md"
		archive = "/user2/repo1/archive/master.zip"
	)
	for _, c := range []struct {
		scope  auth_model.AccessTokenScope
		path   string
		status int
	}{
		{"read:repository", release + att.Name, http.StatusOK},
		{"code:read", release + att.Name, http.StatusForbidden},
		{"code:read", raw, http.StatusOK},
		{"code:read", archive, http.StatusOK},
		{"pull_request:manage", raw, http.StatusForbidden},
		{"pull_request:manage", archive, http.StatusForbidden},
		{"pull_request:read", raw, http.StatusForbidden},
		{"pull_request:read", archive, http.StatusForbidden},
	} {
		t.Run(fmt.Sprintf("%s %s", c.scope, c.path), func(t *testing.T) {
			MakeRequest(t, NewRequest(t, "GET", c.path).AddTokenAuth(getUserToken(t, "user2", c.scope)), c.status)
		})
	}
}

// the wiki's raw files are no token route: a token of any scope is not read there, so a private wiki stays hidden
func TestWebWikiRawTakesNoToken(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	const wiki = "/user2/repo1/wiki/raw/jpeg.jpg"
	MakeRequest(t, NewRequest(t, "GET", wiki), http.StatusOK) // public
	_, err := db.GetEngine(t.Context()).Exec("UPDATE repository SET is_private = ? WHERE id = 1", true)
	require.NoError(t, err)
	loginUser(t, "user2").MakeRequest(t, NewRequest(t, "GET", wiki), http.StatusOK)
	for _, scope := range []auth_model.AccessTokenScope{"code:read", "wiki:read", "read:repository", "all"} {
		MakeRequest(t, NewRequest(t, "GET", wiki).AddTokenAuth(getUserToken(t, "user2", scope)), http.StatusNotFound)
	}
}

// the token form takes scope names exactly as they are written
func TestWebTokenCreationScopeSpelling(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	session := loginUser(t, "user2")
	for i, scope := range []string{"Code:Read", " code:read", "code:read ", "CODE:READ", "code:admin"} {
		name := fmt.Sprintf("fine-spelling-%d", i)
		resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", "/user/settings/keys/tokens/new", map[string]string{
			"name": name, "scope": scope, "resource": "all",
		}), NoExpectedStatus)
		assert.NotEqual(t, http.StatusSeeOther, resp.Code, "%q", scope)
		unittest.AssertNotExistsBean(t, &auth_model.AccessToken{UID: 2, Name: name})
	}
}

// deleting another user's review works like dismissing it: a token needs pull_request:manage for it
func TestAPIDeleteReviewFineScopes(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	const reviews = "/api/v1/repos/user2/repo1/pulls/3/reviews"
	create := func(token string) int64 {
		req := NewRequestWithJSON(t, "POST", reviews, &api.CreatePullReviewOptions{Body: "fine", Event: "COMMENT"}).AddTokenAuth(token)
		var review api.PullReview
		DecodeJSON(t, MakeRequest(t, req, http.StatusOK), &review)
		return review.ID
	}
	deleteReview := func(id int64, token string, status int) {
		t.Helper()
		MakeRequest(t, NewRequestf(t, "DELETE", "%s/%d", reviews, id).AddTokenAuth(token), status)
	}
	userWrite := getUserToken(t, "user2", "pull_request:write")
	adminWrite := getUserToken(t, "user1", "pull_request:write")
	adminManage := getUserToken(t, "user1", "pull_request:manage")
	adminRepo := getUserToken(t, "user1", "write:repository")

	id := create(userWrite)
	deleteReview(id, adminWrite, http.StatusForbidden)
	unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: id})
	deleteReview(id, adminManage, http.StatusNoContent)
	unittest.AssertNotExistsBean(t, &issues_model.Review{ID: id})

	// the category scope holds manage, and one's own review needs only write
	deleteReview(create(userWrite), adminRepo, http.StatusNoContent)
	deleteReview(create(userWrite), userWrite, http.StatusNoContent)
	deleteReview(create(adminWrite), adminWrite, http.StatusNoContent)
}

// Releases have no fine-grained scope: a token holding every fine-grained scope at its highest level, but not the
// repository category scope, can't create, edit or publish one.
func TestAPIReleaseNeedsRepositoryScope(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	const repo = "/api/v1/repos/user2/repo1"
	var all []auth_model.AccessTokenScope
	for _, r := range auth_model.AccessTokenScopeResources {
		assert.NotEqual(t, "release", r.Name)
		all = append(all, r.Levels[len(r.Levels)-1])
	}
	fine := getUserToken(t, "user2", all...)
	full := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)

	type state struct {
		releases, runs int
		draft          repo_model.Release
	}
	read := func(id int64) (s state) {
		s.releases = unittest.GetCount(t, &repo_model.Release{RepoID: 1})
		s.runs = unittest.GetCount(t, &actions_model.ActionRun{RepoID: 1})
		if id != 0 {
			s.draft = *unittest.AssertExistsAndLoadBean(t, &repo_model.Release{ID: id})
		}
		return s
	}
	noTag := func(tag string) {
		MakeRequest(t, NewRequest(t, "GET", repo+"/tags/"+tag).AddTokenAuth(full), http.StatusNotFound)
	}
	create := map[string]any{"tag_name": "fine-rel", "target_commitish": "master", "name": "fine", "draft": true}
	edit := map[string]any{"name": "edited"}
	publish := map[string]any{"draft": false}

	before := read(0)
	MakeRequest(t, NewRequestWithJSON(t, "POST", repo+"/releases", create).AddTokenAuth(fine), http.StatusForbidden)
	MakeRequest(t, NewRequestWithJSON(t, "POST", repo+"/releases", map[string]any{"tag_name": "fine-rel", "target_commitish": "master"}).
		AddTokenAuth(fine), http.StatusForbidden)
	assert.Equal(t, before, read(0))
	noTag("fine-rel")

	var rel api.Release
	DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", repo+"/releases", create).AddTokenAuth(full), http.StatusCreated), &rel)
	require.True(t, rel.IsDraft)
	link := fmt.Sprintf("%s/releases/%d", repo, rel.ID)

	before = read(rel.ID)
	MakeRequest(t, NewRequestWithJSON(t, "PATCH", link, edit).AddTokenAuth(fine), http.StatusForbidden)
	MakeRequest(t, NewRequestWithJSON(t, "PATCH", link, publish).AddTokenAuth(fine), http.StatusForbidden)
	after := read(rel.ID)
	assert.Equal(t, before, after)
	assert.True(t, after.draft.IsDraft)
	assert.Equal(t, "fine", after.draft.Title)
	noTag("fine-rel")

	DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "PATCH", link, edit).AddTokenAuth(full), http.StatusOK), &rel)
	assert.Equal(t, "edited", rel.Title)
	assert.True(t, rel.IsDraft)
	DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "PATCH", link, publish).AddTokenAuth(full), http.StatusOK), &rel)
	assert.False(t, rel.IsDraft)
	MakeRequest(t, NewRequest(t, "GET", repo+"/tags/fine-rel").AddTokenAuth(full), http.StatusOK)
}
