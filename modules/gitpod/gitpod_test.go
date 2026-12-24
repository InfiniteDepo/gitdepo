// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpod

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTokenScope(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	now := time.Unix(1_800_000_000, 0)
	token, err := NewToken("p-1", "10.git", "receive-pack", now)
	require.NoError(t, err)

	require.NoError(t, VerifyToken(token, "p-1", "10.git", "receive-pack", now))
	require.NoError(t, VerifyToken(token, "p-1", "10.git", "receive-pack", now.Add(TokenLifetime-time.Second)))

	t.Run("another project", func(t *testing.T) {
		require.Error(t, VerifyToken(token, "p-2", "10.git", "receive-pack", now))
		require.Error(t, VerifyToken(token, "p-1-o3", "10.git", "receive-pack", now))
	})
	t.Run("another repository or service", func(t *testing.T) {
		require.Error(t, VerifyToken(token, "p-1", "11.git", "receive-pack", now))
		require.Error(t, VerifyToken(token, "p-1", "10.wiki.git", "receive-pack", now))
		require.Error(t, VerifyToken(token, "p-1", "10.git", "upload-pack", now))
	})
	t.Run("expired", func(t *testing.T) {
		require.Error(t, VerifyToken(token, "p-1", "10.git", "receive-pack", now.Add(TokenLifetime)))
		require.Error(t, VerifyToken(token, "p-1", "10.git", "receive-pack", now.Add(time.Hour)))
	})
	t.Run("issued in the future", func(t *testing.T) {
		require.Error(t, VerifyToken(token, "p-1", "10.git", "receive-pack", now.Add(-time.Minute)))
	})
	t.Run("another key", func(t *testing.T) {
		defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("x", 32))()
		require.Error(t, VerifyToken(token, "p-1", "10.git", "receive-pack", now))
	})
	t.Run("no key", func(t *testing.T) {
		defer test.MockVariableValue(&setting.GitPods.TokenKey, "")()
		require.Error(t, VerifyToken(token, "p-1", "10.git", "receive-pack", now))
		_, err := NewToken("p-1", "10.git", "receive-pack", now)
		require.Error(t, err)
	})
	t.Run("lives too long", func(t *testing.T) {
		key, err := signingKey()
		require.NoError(t, err)
		long, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims{RegisteredClaims: jwt.RegisteredClaims{
			Audience: jwt.ClaimStrings{gitAudience}, Subject: "p-1",
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)),
		}, Folder: "10.git", Service: "receive-pack"}).SignedString(key)
		require.NoError(t, err)
		require.ErrorContains(t, VerifyToken(long, "p-1", "10.git", "receive-pack", now), "too long")
	})
	t.Run("other signing method", func(t *testing.T) {
		none, err := jwt.NewWithClaims(jwt.SigningMethodNone, claims{RegisteredClaims: jwt.RegisteredClaims{
			Audience: jwt.ClaimStrings{gitAudience}, Subject: "p-1",
			IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(time.Second)),
		}, Folder: "10.git", Service: "receive-pack"}).SignedString(jwt.UnsafeAllowNoneSignatureType)
		require.NoError(t, err)
		require.Error(t, VerifyToken(none, "p-1", "10.git", "receive-pack", now))
	})
}

func TestRelayToken(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	now := time.Unix(1_800_000_000, 0)
	relay, err := NewRelayToken("p-1", now)
	require.NoError(t, err)

	share, err := VerifyRelayToken(relay, now)
	require.NoError(t, err)
	assert.Equal(t, "p-1", share)

	_, err = VerifyRelayToken(relay, now.Add(TokenLifetime))
	require.Error(t, err, "expired")

	// the two directions never take each other's tokens
	require.Error(t, VerifyToken(relay, "p-1", "", "", now))
	gitToken, err := NewToken("p-1", "10.git", "upload-pack", now)
	require.NoError(t, err)
	_, err = VerifyRelayToken(gitToken, now)
	require.Error(t, err)

	// only project shares have Git pods
	for _, other := range []string{"o-1-direct", "u-1", ""} {
		token, err := NewRelayToken(other, now)
		require.NoError(t, err)
		_, err = VerifyRelayToken(token, now)
		require.Error(t, err, other)
	}
}

func TestForwardedEnvOnly(t *testing.T) {
	// what Run sends: the hook variables, never configuration
	vars := url.Values{}
	for _, kv := range []string{"GITEA_REPO_ID=5", "GIT_PROTOCOL=version=2", "GITEA_CUSTOM=/tmp/x", "GITEA__SECURITY__SECRET_KEY=x", "GIT_CONFIG_COUNT=1", "PATH=/tmp"} {
		if k, v, ok := strings.Cut(kv, "="); ok && forwardedEnv[k] {
			vars.Set(k, v)
		}
	}
	assert.Equal(t, "GITEA_REPO_ID=5&GIT_PROTOCOL=version%3D2", vars.Encode())
}

func TestRouted(t *testing.T) {
	assert.False(t, Routed("p-1"))
	defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
	assert.True(t, Routed("p-1"))
	assert.True(t, Routed("p-1-o2"))
	for _, share := range []string{"", "o-1-direct", "u-2"} {
		assert.False(t, Routed(share), share)
	}
}
