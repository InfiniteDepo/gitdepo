// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/auth"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/jwtx"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/tests"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restoreIDTokenKeys puts the ID token key files back as they are now when the test ends, and has the server read
// them again, so a test that rotates the key leaves one key in the JWKS for the tests after it.
func restoreIDTokenKeys(t *testing.T) {
	t.Helper()
	keyPath := filepath.Join(setting.AppDataPath, "actions_id_token", "private.pem") // the default of the test configs
	keyPEM, err := os.ReadFile(keyPath)
	require.NoError(t, err)
	before, err := filepath.Glob(keyPath + ".previous.*")
	require.NoError(t, err)
	keys, err := actions_service.IDTokenKeys()
	require.NoError(t, err)
	kid := keys.Current.ID()
	t.Cleanup(func() {
		require.NoError(t, os.WriteFile(keyPath, keyPEM, 0o600))
		after, err := filepath.Glob(keyPath + ".previous.*")
		require.NoError(t, err)
		for _, path := range after {
			if !slices.Contains(before, path) {
				require.NoError(t, os.Remove(path))
			}
		}
		// a key ID the server doesn't know makes it read the files again (at most every few seconds)
		assert.Eventually(t, func() bool {
			_, _ = actions_service.IDTokenKey("restore")
			keys, err := actions_service.IDTokenKeys()
			return err == nil && keys.Current.ID() == kid && len(keys.Keys(time.Now())) == 1
		}, 15*time.Second, 500*time.Millisecond)
	})
}

// verifyIDToken checks the signature of an ID token with the JWKS key its kid names.
func verifyIDToken(t *testing.T, token string) (jwt.MapClaims, error) {
	t.Helper()
	var jwks jwksResponse
	DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", "/api/actions/.well-known/keys"), http.StatusOK), &jwks)
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(token, claims, func(tok *jwt.Token) (any, error) {
		for _, key := range jwks["keys"] {
			if key["kid"] == tok.Header["kid"] {
				jwk := map[string]any{}
				for k, v := range key {
					jwk[k] = v
				}
				return jwtx.ParseJWKToPublicKey(jwk)
			}
		}
		return nil, fmt.Errorf("kid %v is not in the JWKS", tok.Header["kid"])
	})
	return claims, err
}

func TestActionsIDTokenKeyRotation(t *testing.T) {
	t.Run("rotate", func(t *testing.T) { testActionsIDTokenKeyRotation(t) })

	// the snapshot put the key back: the next tests see one key again
	defer tests.PrepareTestEnv(t)()
	var jwks jwksResponse
	DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", "/api/actions/.well-known/keys"), http.StatusOK), &jwks)
	assert.Len(t, jwks["keys"], 1)
}

func testActionsIDTokenKeyRotation(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		restoreIDTokenKeys(t)

		task, err := actions_model.GetTaskByID(db.DefaultContext, 48)
		require.NoError(t, err)
		require.NoError(t, task.LoadAttributes(db.DefaultContext))
		gitCtx, err := actions_service.GenerateGiteaContext(task.Job.Run, task.Job)
		require.NoError(t, err)
		runtimeToken, err := actions_service.CreateAuthorizationToken(task, gitCtx, true, &repo_model.ActionsConfig{})
		require.NoError(t, err)

		ai := &auth.AuthorizedIntegration{
			UserID: 2, Scope: auth.AccessTokenScopeAll, Issuer: "urn:forgejo:authorized-integrations:actions", ResourceAllRepos: true,
			ClaimRules: &auth.ClaimRules{Rules: []auth.ClaimRule{{Claim: "sub", Comparison: auth.ClaimEqual, Value: "repo:user5-5/repo4-4:ref:refs/heads/master"}}},
		}
		require.NoError(t, auth.InsertAuthorizedIntegration(t.Context(), ai))

		idToken := func(t *testing.T) string {
			t.Helper()
			var r getTokenResponse
			req := NewRequest(t, "GET", "/api/actions/_apis/pipelines/workflows/792/idtoken?placeholder=true&audience="+url.QueryEscape(ai.Audience)).AddTokenAuth(runtimeToken)
			DecodeJSON(t, MakeRequest(t, req, http.StatusOK), &r)
			return r.Value
		}

		before := idToken(t)
		beforeClaims, err := verifyIDToken(t, before)
		require.NoError(t, err)
		again, err := verifyIDToken(t, idToken(t))
		require.NoError(t, err)
		assert.NotEmpty(t, beforeClaims["jti"])
		assert.NotEqual(t, beforeClaims["jti"], again["jti"], "two tokens never share a jti")

		keys, err := actions_service.IDTokenKeys()
		require.NoError(t, err)
		oldKID := keys.Signing(time.Now()).ID()
		since := auditSinceID(t)
		resp, extra := private.RotateActionsIDTokenKey(t.Context())
		require.NoError(t, extra.Error)
		keys, err = actions_service.IDTokenKeys()
		require.NoError(t, err)
		newKID := keys.Current.ID()
		require.NotEqual(t, oldKID, newKID)
		assert.Contains(t, resp.Text, newKID)

		entry := auditOne(t, since, "admin.actions.id_token_key_rotated")
		assert.Equal(t, audit_model.ActorCLI, entry.ActorType)
		assert.Equal(t, oldKID, auditData(t, entry)["previous_kid"])
		assert.Equal(t, newKID, auditData(t, entry)["kid"])

		// the JWKS publishes the new key first and the old one next to it
		var jwks jwksResponse
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", "/api/actions/.well-known/keys"), http.StatusOK), &jwks)
		require.Len(t, jwks["keys"], 2)
		assert.Equal(t, newKID, jwks["keys"][0]["kid"])
		assert.Equal(t, oldKID, jwks["keys"][1]["kid"])

		t.Run("token signed before the rotation still verifies", func(t *testing.T) {
			_, err := verifyIDToken(t, before)
			require.NoError(t, err)

			// also where gitdepo itself accepts it, as an authorized integration
			MakeRequest(t, NewRequest(t, "GET", "/api/v1/user").AddTokenAuth(before), http.StatusOK)
		})

		t.Run("the old key signs until every instance knows the new one", func(t *testing.T) {
			after := idToken(t)
			parsed, _, err := jwt.NewParser().ParseUnverified(after, jwt.MapClaims{})
			require.NoError(t, err)
			assert.Equal(t, oldKID, parsed.Header["kid"])
			_, err = verifyIDToken(t, after)
			require.NoError(t, err)
			assert.Equal(t, newKID, keys.Signing(time.Now().Add(actions_service.IDTokenKeyReload)).ID())
		})

		t.Run("a token signed with the new key verifies at once", func(t *testing.T) {
			// as one from an instance whose clock is a little ahead
			newSigned, err := keys.Current.JWT(beforeClaims)
			require.NoError(t, err)
			_, err = verifyIDToken(t, newSigned)
			require.NoError(t, err)
			MakeRequest(t, NewRequest(t, "GET", "/api/v1/user").AddTokenAuth(newSigned), http.StatusOK)
		})

		t.Run("the old key retires after the tokens it signed have expired", func(t *testing.T) {
			require.Len(t, keys.Previous, 1)
			retireAt := keys.Previous[0].RetireAt
			exp, err := beforeClaims.GetExpirationTime()
			require.NoError(t, err)
			assert.True(t, retireAt.After(exp.Time), "retires at %s, after the token expired at %s", retireAt, exp.Time)
			assert.Len(t, keys.Keys(retireAt.Add(-time.Second)), 2)
			assert.Len(t, keys.Keys(retireAt), 1)
			assert.Nil(t, keys.Key(oldKID, retireAt))
		})
	})
}
