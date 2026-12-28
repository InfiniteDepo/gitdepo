// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	packages_model "forgejo.org/models/packages"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/timeutil"
	packages_service "forgejo.org/services/packages"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Packages honour an access token's repository limits on every way a token reaches the package registry.
func TestPackagesHonourTokenRepositoryLimits(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	const (
		privateOwner = "privated_org" // a private organization owned by user5
		publicOwner  = "user2"
		seeded       = "limits"
	)
	const blob = "token limits"
	digest := "sha256:" + sha256Hash(blob)

	// what a registry answers to a read, a write and a delete that it lets through
	type registry struct {
		typ                 packages_model.Type
		read, write, del    func(owner, name string) *RequestWrapper
		readOK, wrOK, delOK int
	}
	generic := registry{
		typ: packages_model.TypeGeneric,
		read: func(owner, name string) *RequestWrapper {
			return NewRequestf(t, "GET", "/api/packages/%s/generic/%s/1.0/f.bin", owner, name)
		},
		write: func(owner, name string) *RequestWrapper {
			return NewRequestWithBody(t, "PUT", fmt.Sprintf("/api/packages/%s/generic/%s/1.0/f.bin", owner, name), strings.NewReader(blob))
		},
		del: func(owner, name string) *RequestWrapper {
			return NewRequestf(t, "DELETE", "/api/packages/%s/generic/%s/1.0", owner, name)
		},
		readOK: http.StatusOK, wrOK: http.StatusCreated, delOK: http.StatusNoContent,
	}
	containers := registry{
		typ: packages_model.TypeContainer,
		read: func(owner, name string) *RequestWrapper {
			return NewRequestf(t, "GET", "/v2/%s/%s/blobs/%s", owner, name, digest)
		},
		write: func(owner, name string) *RequestWrapper {
			return NewRequestWithBody(t, "POST", fmt.Sprintf("/v2/%s/%s/blobs/uploads?digest=%s", owner, name, digest), strings.NewReader(blob))
		},
		del: func(owner, name string) *RequestWrapper {
			return NewRequestf(t, "DELETE", "/v2/%s/%s/blobs/%s", owner, name, digest)
		},
		readOK: http.StatusOK, wrOK: http.StatusCreated, delOK: http.StatusAccepted,
	}

	exists := func(owner, name string, typ packages_model.Type) bool {
		u := unittest.AssertExistsAndLoadBean(t, &user_model.User{LowerName: owner})
		has, err := db.GetEngine(db.DefaultContext).Exist(&packages_model.Package{OwnerID: u.ID, Type: typ, LowerName: name})
		require.NoError(t, err)
		return has
	}

	// a package of each type for each owner, uploaded by the owner with their password
	for owner, uploader := range map[string]string{privateOwner: "user5", publicOwner: publicOwner, "user5": "user5", "user1": "user1"} {
		for _, r := range []registry{generic, containers} {
			MakeRequest(t, r.write(owner, seeded).AddBasicAuth(uploader), r.wrOK)
			require.True(t, exists(owner, seeded, r.typ))
		}
	}

	// the ways a token reaches the registry: login answers the credential the requests then carry
	type path struct {
		name  string
		reg   registry
		login func(t *testing.T, user, token string) (string, int)
		auth  func(req *RequestWrapper, user, cred string) *RequestWrapper
	}
	bearer := func(req *RequestWrapper, _, cred string) *RequestWrapper { return req.AddTokenAuth(cred) }
	basic := func(req *RequestWrapper, user, cred string) *RequestWrapper {
		req.Request.SetBasicAuth(user, cred)
		return req
	}
	paths := []path{
		{name: "bearer", reg: generic, auth: bearer},
		{name: "basic", reg: generic, auth: basic},
		{name: "nuget api key", reg: generic, auth: func(req *RequestWrapper, _, cred string) *RequestWrapper {
			addNuGetAPIKeyHeader(req, cred)
			return req
		}},
		{name: "conan login", reg: generic, auth: bearer, login: func(t *testing.T, _, token string) (string, int) {
			// at a public owner, which every signed-in user may read
			resp := MakeRequest(t, NewRequestf(t, "GET", "/api/packages/%s/conan/v1/users/authenticate", publicOwner).AddTokenAuth(token), NoExpectedStatus)
			return resp.Body.String(), resp.Code
		}},
		{name: "container login", reg: containers, auth: bearer, login: func(t *testing.T, user, token string) (string, int) {
			resp := MakeRequest(t, basic(NewRequest(t, "GET", "/v2/token"), user, token), NoExpectedStatus)
			if resp.Code != http.StatusOK {
				return "", resp.Code
			}
			var body struct{ Token string }
			DecodeJSON(t, resp, &body)
			return body.Token, resp.Code
		}},
	}

	selectedToken := func(t *testing.T, user *user_model.User) string {
		// a row the token forms no longer make: package scopes can't be combined with selected repositories
		token := &auth_model.AccessToken{UID: user.ID, Name: fmt.Sprintf("selected-%d", tokenCounter.Add(1)), Scope: auth_model.AccessTokenScopeWritePackage}
		require.NoError(t, auth_model.NewAccessToken(audit_model.WithSystem(db.DefaultContext, "test"), token, []*auth_model.AccessTokenResourceRepo{{RepoID: 1}}))
		return token.Token
	}

	newName := func() string { return fmt.Sprintf("limits-%d", tokenCounter.Add(1)) }

	for _, p := range paths {
		for _, actor := range []string{"user1", "user5"} { // a site admin, and the owner of the private organization
			t.Run(p.name+"/"+actor, func(t *testing.T) {
				user := unittest.AssertExistsAndLoadBean(t, &user_model.User{Name: actor})
				session := loginUser(t, actor)
				do := func(t *testing.T, req *RequestWrapper, cred string, status int) {
					t.Helper()
					MakeRequest(t, p.auth(req, actor, cred), status)
				}
				login := func(t *testing.T, token string) (string, int) {
					if p.login == nil {
						return token, http.StatusOK
					}
					return p.login(t, actor, token)
				}
				refused := func(t *testing.T, cred, owner string) {
					t.Helper()
					name := newName()
					do(t, p.reg.write(owner, name), cred, http.StatusForbidden)
					assert.False(t, exists(owner, name, p.reg.typ), "nothing is uploaded")
					do(t, p.reg.del(owner, seeded), cred, http.StatusForbidden)
					assert.True(t, exists(owner, seeded, p.reg.typ), "nothing is deleted")
					MakeRequest(t, p.reg.read(owner, seeded).AddBasicAuth(owner2uploader(owner)), p.reg.readOK)
				}

				t.Run("unrestricted", func(t *testing.T) {
					defer tests.PrintCurrentTest(t)()

					cred, status := login(t, getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWritePackage))
					require.Equal(t, http.StatusOK, status)
					name := newName()
					do(t, p.reg.read(privateOwner, seeded), cred, p.reg.readOK)
					do(t, p.reg.write(privateOwner, name), cred, p.reg.wrOK)
					assert.True(t, exists(privateOwner, name, p.reg.typ))
					do(t, p.reg.del(privateOwner, name), cred, p.reg.delOK)
				})

				t.Run("selected repositories", func(t *testing.T) {
					defer tests.PrintCurrentTest(t)()

					cred, status := login(t, selectedToken(t, user))
					if p.login != nil {
						// no login token is made from it
						assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, status)
						return
					}
					for _, owner := range []string{privateOwner, publicOwner, actor} {
						do(t, p.reg.read(owner, seeded), cred, http.StatusForbidden)
						refused(t, cred, owner)
					}
				})

				t.Run("public only", func(t *testing.T) {
					defer tests.PrintCurrentTest(t)()

					cred, status := login(t, getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeWritePackage))
					require.Equal(t, http.StatusOK, status)

					do(t, p.reg.read(privateOwner, seeded), cred, http.StatusForbidden)
					refused(t, cred, privateOwner)

					// what is public stays readable, and only readable
					do(t, p.reg.read(publicOwner, seeded), cred, p.reg.readOK)
					refused(t, cred, publicOwner)
					refused(t, cred, actor)
				})
			})
		}
	}

	t.Run("container catalog", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()

		admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{Name: "user1"})
		session := loginUser(t, admin.Name)
		catalog := func(t *testing.T, token string, status int) []string {
			t.Helper()
			resp := MakeRequest(t, basic(NewRequest(t, "GET", "/v2/_catalog"), admin.Name, token), status)
			var body struct{ Repositories []string }
			if status == http.StatusOK {
				DecodeJSON(t, resp, &body)
			}
			return body.Repositories
		}
		private, public := privateOwner+"/"+seeded, publicOwner+"/"+seeded

		// the catalog lists images with a manifest
		const config = `{}`
		configDigest := "sha256:" + sha256Hash(config)
		manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"%s","size":%d},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":"%s","size":%d}]}`,
			configDigest, len(config), digest, len(blob))
		for _, owner := range []string{privateOwner, publicOwner} {
			req := NewRequestWithBody(t, "POST", fmt.Sprintf("/v2/%s/%s/blobs/uploads?digest=%s", owner, seeded, configDigest), strings.NewReader(config))
			MakeRequest(t, req.AddBasicAuth(owner2uploader(owner)), http.StatusCreated)
			req = NewRequestWithBody(t, "PUT", fmt.Sprintf("/v2/%s/%s/manifests/latest", owner, seeded), strings.NewReader(manifest)).
				SetHeader("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			MakeRequest(t, req.AddBasicAuth(owner2uploader(owner)), http.StatusCreated)
		}

		all := catalog(t, getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadPackage), http.StatusOK)
		assert.Contains(t, all, private)
		assert.Contains(t, all, public)

		publicOnly := catalog(t, getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeReadPackage), http.StatusOK)
		assert.NotContains(t, publicOnly, private)
		assert.Contains(t, publicOnly, public)

		catalog(t, selectedToken(t, admin), http.StatusUnauthorized)
	})

	t.Run("login token without a scope", func(t *testing.T) {
		defer tests.PrintCurrentTest(t)()

		// A login token made from a token credential always names its scope; one that names none is refused, while
		// one made from a password has none to name.
		admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{Name: "user1"})
		mint := func(cred audit_model.Credential) string {
			token, err := packages_service.CreateAuthorizationToken(db.DefaultContext, admin, "", optional.None[timeutil.TimeStamp](), cred)
			require.NoError(t, err)
			return token
		}
		for _, typ := range []string{audit_model.CredentialAccessToken, audit_model.CredentialOAuth2Grant, audit_model.CredentialAuthorizedIntegration} {
			cred := mint(audit_model.Credential{Type: typ, ID: 1, OwnerID: admin.ID})
			name := newName()
			MakeRequest(t, generic.read(privateOwner, seeded).AddTokenAuth(cred), http.StatusUnauthorized)
			MakeRequest(t, generic.write(privateOwner, name).AddTokenAuth(cred), http.StatusUnauthorized)
			assert.False(t, exists(privateOwner, name, generic.typ))
			MakeRequest(t, containers.read(privateOwner, seeded).AddTokenAuth(cred), http.StatusUnauthorized)
		}
		MakeRequest(t, generic.read(privateOwner, seeded).AddTokenAuth(mint(audit_model.Credential{Type: audit_model.CredentialPassword, OwnerID: admin.ID})), http.StatusOK)
	})
}

// owner2uploader is the user who may read the packages of a test owner with their password.
func owner2uploader(owner string) string {
	if owner == "privated_org" {
		return "user5"
	}
	return owner
}
