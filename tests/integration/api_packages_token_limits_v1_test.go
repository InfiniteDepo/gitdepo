// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	packages_model "forgejo.org/models/packages"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/routers"
	packages_service "forgejo.org/services/packages"
	"forgejo.org/tests"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// limitedReposToken is a token of user limited to selected repositories, a row the token forms no longer make with a
// package scope.
func limitedReposToken(t *testing.T, user *user_model.User, scope auth_model.AccessTokenScope) string {
	t.Helper()
	token := &auth_model.AccessToken{UID: user.ID, Name: fmt.Sprintf("selected-%d", tokenCounter.Add(1)), Scope: scope}
	require.NoError(t, auth_model.NewAccessToken(audit_model.WithSystem(db.DefaultContext, "test"), token, []*auth_model.AccessTokenResourceRepo{{RepoID: 1}}))
	return token.Token
}

func uploadGenericPackage(t *testing.T, owner, name, uploader string) {
	t.Helper()
	req := NewRequestWithBody(t, "PUT", fmt.Sprintf("/api/packages/%s/generic/%s/1.0/f.bin", owner, name), strings.NewReader("token limits"))
	MakeRequest(t, req.AddBasicAuth(uploader), http.StatusCreated)
}

// The package API honours an access token's repository limits, as the package registries do.
func TestPackagesAPIHonoursTokenRepositoryLimits(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	type owner struct {
		name, uploader, repo string
		public               bool
		actors               []string // who may write its packages: the site admin, and its owner
	}
	owners := []owner{
		{name: "privated_org", uploader: "user5", repo: "private_repo_on_private_org", actors: []string{"user1", "user5"}},
		{name: "limited_org", uploader: "user1", repo: "public_repo_on_limited_org", actors: []string{"user1"}},
		{name: "user2", uploader: "user2", repo: "repo1", public: true, actors: []string{"user1", "user2"}},
	}
	const linked, unlinked = "limits-linked", "limits-unlinked"

	pkg := func(t *testing.T, o owner, name string) *packages_model.Package {
		t.Helper()
		u := unittest.AssertExistsAndLoadBean(t, &user_model.User{LowerName: o.name})
		return unittest.AssertExistsAndLoadBean(t, &packages_model.Package{OwnerID: u.ID, Type: packages_model.TypeGeneric, LowerName: name})
	}
	repoOf := func(t *testing.T, o owner) *repo_model.Repository {
		t.Helper()
		u := unittest.AssertExistsAndLoadBean(t, &user_model.User{LowerName: o.name})
		return unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{OwnerID: u.ID, LowerName: o.repo})
	}
	for _, o := range owners {
		repo := repoOf(t, o)
		if !repo.UnitEnabled(db.DefaultContext, unit.TypePackages) {
			require.NoError(t, db.Insert(db.DefaultContext, &repo_model.RepoUnit{RepoID: repo.ID, Type: unit.TypePackages}))
		}
		uploadGenericPackage(t, o.name, linked, o.uploader)
		uploadGenericPackage(t, o.name, unlinked, o.uploader)
		require.NoError(t, packages_model.SetRepositoryLink(db.DefaultContext, pkg(t, o, linked).ID, repo.ID))
	}
	// nothing was deleted, linked or unlinked
	unchanged := func(t *testing.T, o owner) {
		t.Helper()
		assert.Equal(t, repoOf(t, o).ID, pkg(t, o, linked).RepoID, "still linked")
		assert.Zero(t, pkg(t, o, unlinked).RepoID, "still without a link")
		for _, name := range []string{linked, unlinked} {
			unittest.AssertExistsAndLoadBean(t, &packages_model.PackageVersion{PackageID: pkg(t, o, name).ID, LowerVersion: "1.0"})
		}
	}

	type call struct {
		name, method, path string
		write              bool
		ok                 int
	}
	// every route of the package API; link takes a package without a link, the rest a linked one
	calls := func(o owner, linked, unlinked string) []call {
		base := "/api/v1/packages/" + o.name
		return []call{
			{name: "list", method: "GET", path: base, ok: http.StatusOK},
			{name: "get", method: "GET", path: base + "/generic/" + linked + "/1.0", ok: http.StatusOK},
			{name: "files", method: "GET", path: base + "/generic/" + linked + "/1.0/files", ok: http.StatusOK},
			{name: "link", method: "POST", path: base + "/generic/" + unlinked + "/-/link/" + o.repo, write: true, ok: http.StatusCreated},
			{name: "unlink", method: "POST", path: base + "/generic/" + linked + "/-/unlink", write: true, ok: http.StatusNoContent},
			{name: "delete", method: "DELETE", path: base + "/generic/" + linked + "/1.0", write: true, ok: http.StatusNoContent},
		}
	}

	for _, o := range owners {
		for _, actor := range o.actors {
			t.Run(o.name+"/"+actor, func(t *testing.T) {
				user := unittest.AssertExistsAndLoadBean(t, &user_model.User{Name: actor})
				session := loginUser(t, actor)

				t.Run("selected repositories", func(t *testing.T) {
					defer tests.PrintCurrentTest(t)()

					token := limitedReposToken(t, user, auth_model.AccessTokenScopeWritePackage)
					for _, c := range calls(o, linked, unlinked) {
						MakeRequest(t, NewRequest(t, c.method, c.path).AddTokenAuth(token), http.StatusForbidden)
					}
					unchanged(t, o)
				})

				t.Run("public only", func(t *testing.T) {
					defer tests.PrintCurrentTest(t)()

					token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeWritePackage)
					for _, c := range calls(o, linked, unlinked) {
						status := http.StatusForbidden
						if o.public && !c.write {
							status = c.ok // what is public stays readable, and only readable
						}
						resp := MakeRequest(t, NewRequest(t, c.method, c.path).AddTokenAuth(token), NoExpectedStatus)
						assert.Equal(t, status, resp.Code, c.name)
					}
					unchanged(t, o)
				})

				if !user.IsAdmin && actor != o.name {
					return // a member who can't write the organization's repository, which a link needs
				}
				// an unrestricted token and a password still do everything, on packages of their own
				for name, auth := range map[string]func(req *RequestWrapper) *RequestWrapper{
					"unrestricted": func(req *RequestWrapper) *RequestWrapper {
						return req.AddTokenAuth(getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWritePackage))
					},
					"password": func(req *RequestWrapper) *RequestWrapper { return req.AddBasicAuth(actor) },
				} {
					t.Run(name, func(t *testing.T) {
						defer tests.PrintCurrentTest(t)()

						a, b := fmt.Sprintf("limits-%d", tokenCounter.Add(1)), fmt.Sprintf("limits-%d", tokenCounter.Add(1))
						uploadGenericPackage(t, o.name, a, o.uploader)
						uploadGenericPackage(t, o.name, b, o.uploader)
						require.NoError(t, packages_model.SetRepositoryLink(db.DefaultContext, pkg(t, o, a).ID, repoOf(t, o).ID))
						for _, c := range calls(o, a, b) {
							resp := MakeRequest(t, auth(NewRequest(t, c.method, c.path)), NoExpectedStatus)
							assert.Equal(t, c.ok, resp.Code, c.name)
						}
						assert.Equal(t, repoOf(t, o).ID, pkg(t, o, b).RepoID, "linked")
						MakeRequest(t, NewRequestf(t, "GET", "/api/v1/packages/%s/generic/%s/1.0", o.name, a).AddBasicAuth(o.uploader), http.StatusNotFound) // deleted
						unchanged(t, o)
					})
				}
			})
		}
	}
}

// The quota lists name an owner's packages, so they follow the same limits.
func TestQuotaPackageListHonoursTokenRepositoryLimits(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer test.MockVariableValue(&setting.Quota.Enabled, true)()
	defer test.MockVariableValue(&testWebRoutes, routers.NormalRoutes())()

	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{Name: "user2"})
	session := loginUser(t, user.Name)
	list := func(token string, status int) {
		t.Helper()
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/user/quota/packages").AddTokenAuth(token), status)
	}
	list(limitedReposToken(t, user, "read:user,read:package"), http.StatusForbidden)
	list(getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadUser, auth_model.AccessTokenScopeReadPackage), http.StatusOK)
	list(getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeReadUser, auth_model.AccessTokenScopeReadPackage), http.StatusOK)

	// a public-only token doesn't read the packages of an owner who isn't public
	limited := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 33})
	require.True(t, limited.Visibility.IsLimited())
	list(getTokenForLoggedInUser(t, loginUser(t, limited.Name), auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeReadUser, auth_model.AccessTokenScopeReadPackage), http.StatusForbidden)
}

// A public-only token reads the packages of public owners only: an owner of limited visibility isn't public.
func TestPackagesLimitedOwnerIsNotPublic(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	setOAuth2AppPolicy(t, setting.OAuth2AppPolicyState{Mode: setting.OAuth2AppPolicyEveryone})

	const owner, public, name = "limited_org", "user2", "limited"
	const blob = "limited owner"
	digest := "sha256:" + sha256Hash(blob)
	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{Name: "user2"})
	session := loginUser(t, user.Name)

	for o, uploader := range map[string]string{owner: "user1", public: public} {
		uploadGenericPackage(t, o, name, uploader)
		req := NewRequestWithBody(t, "POST", fmt.Sprintf("/v2/%s/%s/blobs/uploads?digest=%s", o, name, digest), strings.NewReader(blob))
		MakeRequest(t, req.AddBasicAuth(uploader), http.StatusCreated)
	}
	generic := func(o string) *RequestWrapper {
		return NewRequestf(t, "GET", "/api/packages/%s/generic/%s/1.0/f.bin", o, name)
	}
	containerLogin := func(t *testing.T, token string) string {
		t.Helper()
		req := NewRequest(t, "GET", "/v2/token")
		req.Request.SetBasicAuth(user.Name, token)
		var body struct{ Token string }
		DecodeJSON(t, MakeRequest(t, req, http.StatusOK), &body)
		return body.Token
	}
	// what each credential reads: a generic package, a container blob with its login token, and the package API
	reads := func(t *testing.T, cred, o string, status int, container bool) {
		t.Helper()
		MakeRequest(t, generic(o).AddTokenAuth(cred), status)
		if container {
			MakeRequest(t, NewRequestf(t, "GET", "/v2/%s/%s/blobs/%s", o, name, digest).AddTokenAuth(containerLogin(t, cred)), status)
		}
		MakeRequest(t, NewRequestf(t, "GET", "/api/v1/packages/%s", o).AddTokenAuth(cred), status)
	}
	integration := func(t *testing.T, scope auth_model.AccessTokenScope, allRepos bool) string {
		ait := newAITester(t, func(ai *auth_model.AuthorizedIntegration) {
			ai.Scope, ai.UserID, ai.ResourceAllRepos = scope, user.ID, allRepos
		})
		t.Cleanup(ait.close)
		return ait.signedJWT()
	}

	for kind, creds := range map[string]struct{ all, publicOnly string }{
		"access token": {
			all:        getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWritePackage),
			publicOnly: getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeWritePackage),
		},
		"authorized integration": {
			all:        integration(t, auth_model.AccessTokenScopeWritePackage, true),
			publicOnly: integration(t, "public-only,write:package", true),
		},
		"oauth2 grant": { // the container registry login takes no OAuth2 token
			all:        fineScopeGrantToken(t, user, "openid write:package"),
			publicOnly: fineScopeGrantToken(t, user, "openid public-only write:package"),
		},
	} {
		t.Run(kind, func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()

			container := kind != "oauth2 grant"
			reads(t, creds.all, owner, http.StatusOK, container)
			reads(t, creds.all, public, http.StatusOK, container)
			reads(t, creds.publicOnly, owner, http.StatusForbidden, container)
			reads(t, creds.publicOnly, public, http.StatusOK, container)

			// only a credential without a limit writes
			fresh := fmt.Sprintf("limited-%d", tokenCounter.Add(1))
			write := func(pkg string) *RequestWrapper {
				return NewRequestWithBody(t, "PUT", fmt.Sprintf("/api/packages/%s/generic/%s/1.0/f.bin", public, pkg), strings.NewReader(blob))
			}
			MakeRequest(t, write(fresh).AddTokenAuth(creds.publicOnly), http.StatusForbidden)
			unittest.AssertNotExistsBean(t, &packages_model.Package{OwnerID: user.ID, Type: packages_model.TypeGeneric, LowerName: fresh})
			MakeRequest(t, write(fresh).AddTokenAuth(creds.all), http.StatusCreated)
		})
	}

	t.Run("authorized integration of selected repositories", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()

		cred := integration(t, auth_model.AccessTokenScopeWritePackage, false)
		MakeRequest(t, generic(public).AddTokenAuth(cred), http.StatusForbidden)
		MakeRequest(t, NewRequestf(t, "GET", "/api/v1/packages/%s", public).AddTokenAuth(cred), http.StatusForbidden)
		req := NewRequest(t, "GET", "/v2/token")
		req.Request.SetBasicAuth(user.Name, cred)
		MakeRequest(t, req, http.StatusUnauthorized) // no login token is made from it
		MakeRequest(t, NewRequestf(t, "GET", "/api/packages/%s/conan/v1/users/authenticate", public).AddTokenAuth(cred), http.StatusForbidden)
		selected := limitedReposToken(t, user, auth_model.AccessTokenScopeWritePackage)
		MakeRequest(t, NewRequestf(t, "GET", "/api/packages/%s/conan/v1/users/authenticate", public).AddTokenAuth(selected), http.StatusForbidden)
	})
}

// A login token (Conan, container registry) is good only while the credential it was made with is.
func TestPackageLoginTokenFollowsItsCredential(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	setOAuth2AppPolicy(t, setting.OAuth2AppPolicyState{Mode: setting.OAuth2AppPolicyEveryone})

	const owner, name = "privated_org", "login"
	const blob = "login token"
	digest := "sha256:" + sha256Hash(blob)
	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{Name: "user5"}) // owns the private organization
	session := loginUser(t, user.Name)
	ctx := audit_model.WithSystem(db.DefaultContext, "test")

	uploadGenericPackage(t, owner, name, user.Name)
	req := NewRequestWithBody(t, "POST", fmt.Sprintf("/v2/%s/%s/blobs/uploads?digest=%s", owner, name, digest), strings.NewReader(blob))
	MakeRequest(t, req.AddBasicAuth(user.Name), http.StatusCreated)

	type login struct {
		name string
		mint func(t *testing.T, cred string) string
		read func(loginToken string) *RequestWrapper
		// renew asks for a login token with a login token
		renew func(loginToken string) *RequestWrapper
	}
	logins := []login{
		{name: "conan", mint: func(t *testing.T, cred string) string {
			t.Helper()
			return MakeRequest(t, NewRequestf(t, "GET", "/api/packages/%s/conan/v1/users/authenticate", owner).AddTokenAuth(cred), http.StatusOK).Body.String()
		}, read: func(loginToken string) *RequestWrapper {
			return NewRequestf(t, "GET", "/api/packages/%s/generic/%s/1.0/f.bin", owner, name).AddTokenAuth(loginToken)
		}, renew: func(loginToken string) *RequestWrapper {
			return NewRequestf(t, "GET", "/api/packages/%s/conan/v1/users/authenticate", owner).AddTokenAuth(loginToken)
		}},
		{name: "container", mint: func(t *testing.T, cred string) string {
			t.Helper()
			req := NewRequest(t, "GET", "/v2/token")
			req.Request.SetBasicAuth(user.Name, cred)
			var body struct{ Token string }
			DecodeJSON(t, MakeRequest(t, req, http.StatusOK), &body)
			return body.Token
		}, read: func(loginToken string) *RequestWrapper {
			return NewRequestf(t, "GET", "/v2/%s/%s/blobs/%s", owner, name, digest).AddTokenAuth(loginToken)
		}, renew: func(loginToken string) *RequestWrapper {
			return NewRequest(t, "GET", "/v2/token").AddTokenAuth(loginToken)
		}},
	}

	for _, l := range logins {
		t.Run(l.name, func(t *testing.T) {
			// the login token of another access token, which keeps working throughout
			other := l.mint(t, getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadPackage))
			works := func(t *testing.T, loginToken string, works bool) {
				t.Helper()
				status := http.StatusUnauthorized
				if works {
					status = http.StatusOK
				}
				MakeRequest(t, l.read(loginToken), status)
				MakeRequest(t, l.read(other), http.StatusOK)
			}

			t.Run("access token", func(t *testing.T) {
				defer tests.PrintCurrentTest(t)()

				token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadPackage)
				loginToken := l.mint(t, token)
				works(t, loginToken, true)

				row, err := auth_model.GetAccessTokenBySHA(db.DefaultContext, token)
				require.NoError(t, err)

				// a login token made with a login token ends when that one does
				ends := timeutil.TimeStamp(time.Now().Add(time.Hour).Unix())
				short, err := packages_service.CreateAuthorizationToken(ctx, user, auth_model.AccessTokenScopeReadPackage, optional.Some(ends),
					audit_model.Credential{Type: audit_model.CredentialAccessToken, ID: row.ID, OwnerID: user.ID})
				require.NoError(t, err)
				renewed := strings.TrimSpace(MakeRequest(t, l.renew(short), http.StatusOK).Body.String())
				if strings.HasPrefix(renewed, "{") {
					var body struct{ Token string }
					require.NoError(t, json.Unmarshal([]byte(renewed), &body))
					renewed = body.Token
				}
				claims := jwt.RegisteredClaims{}
				_, _, err = jwt.NewParser().ParseUnverified(renewed, &claims)
				require.NoError(t, err)
				assert.Equal(t, ends.AsTime().Unix(), claims.ExpiresAt.Unix())
				works(t, renewed, true)

				// regenerated: what was made before ends, what is made with the new secret works
				fresh, err := auth_model.RegenerateAccessTokenByID(ctx, row.ID, user.ID)
				require.NoError(t, err)
				works(t, loginToken, false)
				loginToken = l.mint(t, fresh.Token)
				works(t, loginToken, true)

				// expired
				setExpiry := func(unix int64) {
					_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE access_token SET expires_unix = ? WHERE id = ?", unix, row.ID)
					require.NoError(t, err)
				}
				setExpiry(time.Now().Unix() - 60)
				works(t, loginToken, false)
				MakeRequest(t, l.renew(loginToken), http.StatusUnauthorized)
				setExpiry(0)
				works(t, loginToken, true)

				require.NoError(t, auth_model.DeleteAccessTokenByID(ctx, row.ID, user.ID))
				works(t, loginToken, false)
			})

			t.Run("job token", func(t *testing.T) {
				defer tests.PrintCurrentTest(t)()

				task := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47})
				setStatus := func(status actions_model.Status) {
					_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE action_task SET status = ? WHERE id = ?", status, task.ID)
					require.NoError(t, err)
				}
				setStatus(actions_model.StatusRunning)
				loginToken, err := packages_service.CreateAuthorizationToken(db.DefaultContext, user, auth_model.AccessTokenScopeReadPackage,
					optional.None[timeutil.TimeStamp](), audit_model.Credential{Type: audit_model.CredentialActionsTask, ID: task.ID})
				require.NoError(t, err)
				works(t, loginToken, true)
				setStatus(actions_model.StatusSuccess) // the job ended
				works(t, loginToken, false)
			})

			t.Run("authorized integration", func(t *testing.T) {
				defer tests.PrintCurrentTest(t)()

				ait := newAITester(t, func(ai *auth_model.AuthorizedIntegration) {
					ai.Scope, ai.UserID = auth_model.AccessTokenScopeReadPackage, user.ID
				})
				defer ait.close()
				id := ait.authorizedIntegration.ID
				loginToken := l.mint(t, ait.signedJWT())
				works(t, loginToken, true)

				set := func(sql string, args ...any) {
					_, err := db.GetEngine(db.DefaultContext).Exec(append([]any{"UPDATE authorized_integration SET " + sql + " WHERE id = ?"}, append(args, id)...)...)
					require.NoError(t, err)
				}
				// narrowed after the login token was made: another scope, or selected repositories
				set("scope = ?", "public-only,read:package")
				works(t, loginToken, false)
				set("scope = ?", auth_model.AccessTokenScopeReadPackage)
				works(t, loginToken, true)
				set("resource_all_repos = ?", false)
				works(t, loginToken, false)
				set("resource_all_repos = ?", true)
				works(t, loginToken, true)
				// expired
				set("expires_unix = ?", time.Now().Unix()-60)
				works(t, loginToken, false)
				set("expires_unix = 0")
				works(t, loginToken, true)

				require.NoError(t, auth_model.DeleteAuthorizedIntegrationByID(ctx, id, user.ID))
				works(t, loginToken, false)
			})

			t.Run("oauth2 grant", func(t *testing.T) {
				defer tests.PrintCurrentTest(t)()

				if l.name == "container" {
					return // the container registry login takes no OAuth2 token
				}
				loginToken := l.mint(t, fineScopeGrantToken(t, user, "openid read:package"))
				works(t, loginToken, true)

				grant := unittest.AssertExistsAndLoadBean(t, &auth_model.OAuth2Grant{UserID: user.ID}, "scope = 'openid read:package'")
				require.NoError(t, auth_model.RevokeOAuth2Grant(ctx, grant.ID, user.ID))
				works(t, loginToken, false)
			})
		})
	}
}
