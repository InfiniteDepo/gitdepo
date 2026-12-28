// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package auth_test

import (
	"net/netip"
	"strings"
	"testing"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/perm"
	"forgejo.org/models/unittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseAllowedIPsEchoCapped(t *testing.T) {
	// a refused entry is echoed in the error, cut to MaxEchoedAllowedIP characters
	for _, long := range []string{strings.Repeat("x", 5000), "10.0.0.0/" + strings.Repeat("9", 5000), "::/0" + strings.Repeat(" ", 10)} {
		_, err := auth_model.ParseAllowedIPs([]string{long})
		require.ErrorIs(t, err, auth_model.ErrAllowedIPs)
		assert.LessOrEqual(t, len(err.Error()), len(auth_model.ErrAllowedIPs.Error())+auth_model.MaxEchoedAllowedIP+64, err.Error())
	}
	_, err := auth_model.ParseAllowedIPs([]string{strings.Repeat("é", 100)})
	assert.Contains(t, err.Error(), `"`+strings.Repeat("é", auth_model.MaxEchoedAllowedIP)+`"`)
}

func TestParseAllowedIPs(t *testing.T) {
	for in, want := range map[string]string{
		"":                                "",
		" , ":                             "",
		"203.0.113.7":                     "203.0.113.7/32",
		"10.1.2.3/8, 10.0.0.0/8":          "10.0.0.0/8",
		"2001:db8::1/32":                  "2001:db8::/32",
		"::ffff:192.0.2.1":                "192.0.2.1/32",
		"::ffff:192.0.2.0/120":            "192.0.2.0/24",
		"::ffff:0:0/96":                   "0.0.0.0/0",
		"2000::/3":                        "2000::/3",
		"203.0.113.7,2001:db8::7,1.2.3.4": "203.0.113.7/32,2001:db8::7/128,1.2.3.4/32",
	} {
		got, err := auth_model.ParseAllowedIPs(strings.Split(in, ","))
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"localhost", "10.0.0.0/33", "fe80::1%eth0", "1.2.3", "*", "::/0", "::/64", "::ffff:1.2.3.4/64", "::ffff:0:0/95"} {
		_, err := auth_model.ParseAllowedIPs([]string{in})
		require.ErrorIs(t, err, auth_model.ErrAllowedIPs, in)
	}
	_, err := auth_model.ParseAllowedIPs(make([]string, auth_model.MaxAllowedIPs+1))
	require.ErrorIs(t, err, auth_model.ErrAllowedIPs)
}

func TestAccessTokenAllowsIP(t *testing.T) {
	open := &auth_model.AccessToken{}
	assert.True(t, open.AllowsIP(netip.Addr{}), "no list allows any address, also an unknown one")
	tok := &auth_model.AccessToken{AllowedIPs: "10.0.0.0/8,2001:db8::/32"}
	assert.True(t, tok.AllowsIP(netip.MustParseAddr("10.9.8.7")))
	assert.True(t, tok.AllowsIP(netip.MustParseAddr("::ffff:10.9.8.7")))
	assert.True(t, tok.AllowsIP(netip.MustParseAddr("2001:db8::5")))
	assert.False(t, tok.AllowsIP(netip.MustParseAddr("11.0.0.1")))
	assert.False(t, tok.AllowsIP(netip.Addr{}), "an unknown or ambiguous address is outside any list")
	assert.False(t, (&auth_model.AccessToken{AllowedIPs: "garbage"}).AllowsIP(netip.MustParseAddr("10.0.0.1")))
}

func TestValidateAgent(t *testing.T) {
	for typ, ok := range map[auth_model.AccessTokenOwnerType]bool{
		auth_model.AccessTokenOwnerUser: false, auth_model.AccessTokenOwnerOrg: true,
		auth_model.AccessTokenOwnerProject: true, auth_model.AccessTokenOwnerRepo: false,
	} {
		err := auth_model.ValidateAgent(&auth_model.AccessToken{IsAgent: true, OwnerType: typ})
		assert.Equal(t, ok, err == nil, typ)
		require.NoError(t, auth_model.ValidateAgent(&auth_model.AccessToken{OwnerType: typ}))
	}
}

func TestDisableOwnedAccessToken(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := audit_model.WithSystem(t.Context(), "test")
	opts := auth_model.FindOwnedAccessTokensOptions{OwnerType: auth_model.AccessTokenOwnerOrg, OwnerID: 3}
	token := &auth_model.AccessToken{Name: "agent", IsAgent: true, OwnerType: auth_model.AccessTokenOwnerOrg, OwnerID: 3, Mode: perm.AccessModeRead, Scope: "read:repository", ResourceAllRepos: true}
	require.NoError(t, auth_model.NewAccessToken(ctx, token, nil))
	secret := token.Token

	other := auth_model.FindOwnedAccessTokensOptions{OwnerType: auth_model.AccessTokenOwnerOrg, OwnerID: 6}
	require.ErrorAs(t, auth_model.SetOwnedAccessTokenDisabled(ctx, other, token.ID, true, 2, nil), &auth_model.ErrAccessTokenNotExist{}, "another organization's token is not found")

	require.NoError(t, auth_model.SetOwnedAccessTokenDisabled(ctx, opts, token.ID, true, 2, nil))
	got := unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: token.ID})
	assert.True(t, got.IsDisabled())
	assert.EqualValues(t, 2, got.DisabledByID)
	assert.False(t, got.IsUsable())
	_, err := auth_model.GetAccessTokenBySHA(t.Context(), secret)
	require.True(t, auth_model.IsErrAccessTokenDisabled(err), "%v", err)
	// disabling twice changes nothing
	require.NoError(t, auth_model.SetOwnedAccessTokenDisabled(ctx, opts, token.ID, true, 5, nil))
	assert.EqualValues(t, 2, unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: token.ID}).DisabledByID)

	require.NoError(t, auth_model.SetOwnedAccessTokenDisabled(ctx, opts, token.ID, false, 2, nil))
	got = unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: token.ID})
	assert.False(t, got.IsDisabled())
	assert.Zero(t, got.DisabledByID)
	_, err = auth_model.GetAccessTokenBySHA(t.Context(), secret)
	require.NoError(t, err)

	require.NoError(t, auth_model.SetOwnedAccessTokenAllowedIPs(ctx, opts, token.ID, "10.0.0.0/8", nil))
	assert.Equal(t, "10.0.0.0/8", unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: token.ID}).AllowedIPs)
	require.NoError(t, auth_model.SetOwnedAccessTokenAllowedIPs(ctx, opts, token.ID, "", nil))
	assert.Empty(t, unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: token.ID}).AllowedIPs)

	// a change made after the caller read the row refuses the caller's change (its checks used the old row)
	stale := unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: token.ID})
	require.NoError(t, auth_model.SetOwnedAccessTokenAllowedIPs(ctx, opts, token.ID, "10.0.0.0/8", nil))
	require.ErrorIs(t, auth_model.SetOwnedAccessTokenAllowedIPs(ctx, opts, token.ID, "", stale), auth_model.ErrAccessTokenChanged)
	require.NoError(t, auth_model.SetOwnedAccessTokenDisabled(ctx, opts, token.ID, true, 2, nil))
	require.ErrorIs(t, auth_model.SetOwnedAccessTokenDisabled(ctx, opts, token.ID, false, 2, stale), auth_model.ErrAccessTokenChanged)
	got = unittest.AssertExistsAndLoadBean(t, &auth_model.AccessToken{ID: token.ID})
	assert.True(t, got.IsDisabled())
	assert.Equal(t, "10.0.0.0/8", got.AllowedIPs)
	require.NoError(t, auth_model.SetOwnedAccessTokenDisabled(ctx, opts, token.ID, false, 2, got))
	require.NoError(t, auth_model.SetOwnedAccessTokenAllowedIPs(ctx, opts, token.ID, "", got))

	assert.Equal(t, 2, unittest.GetCount(t, &audit_model.Entry{Action: "credential.access_token.disabled", TargetID: token.ID}))
	assert.Equal(t, 2, unittest.GetCount(t, &audit_model.Entry{Action: "credential.access_token.enabled", TargetID: token.ID}))
	assert.Equal(t, 4, unittest.GetCount(t, &audit_model.Entry{Action: "credential.access_token.updated", TargetID: token.ID}))
	created := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "credential.access_token.created", TargetID: token.ID})
	assert.Contains(t, created.Data, `"agent":true`)
}
