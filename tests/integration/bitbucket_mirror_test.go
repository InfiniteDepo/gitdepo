// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"testing"

	audit_model "forgejo.org/models/audit"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	base "forgejo.org/modules/migration"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/services/migrations"
	"forgejo.org/services/migrations/allowlist"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBitbucketMirrorKeepsToken: a pull mirror reuses the stored remote for every sync, so a Bitbucket Data Center
// mirror keeps the token in it (Basic authentication) instead of sending it as a bearer only for the first clone.
func TestBitbucketMirrorKeepsToken(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) })()
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowUnencrypted, true, func() { require.NoError(t, allowlist.Init()) })()
		server := newBitbucketMock(t, map[string]string{"PAY": "Payments"}, map[string][]string{"PAY": {"api"}})
		defer server.Close()
		server.gitHook.Store(new(func(w http.ResponseWriter, r *http.Request, slug string) bool {
			if user, password, ok := r.BasicAuth(); ok && user == "x-token-auth" && password == bitbucketTestToken {
				return false
			}
			w.Header().Set("WWW-Authenticate", `Basic realm="Bitbucket"`)
			w.WriteHeader(http.StatusUnauthorized)
			return true
		}))

		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		repo, err := migrations.MigrateRepository(audit_model.WithCLI(t.Context()), user2, user2.Name, base.MigrateOptions{
			CloneAddr:      server.URL + "/scm/pay/api.git",
			AuthToken:      bitbucketTestToken,
			RepoName:       "bbmirror",
			Mirror:         true,
			GitServiceType: structs.BitbucketDataCenterService,
		}, nil)
		require.NoError(t, err)

		// the address every sync uses
		mirror, err := repo_model.GetMirrorByRepoID(t.Context(), repo.ID)
		require.NoError(t, err)
		addr, err := mirror.DecryptRemoteAddress()
		require.NoError(t, err)
		has, value := addr.Get()
		require.True(t, has)
		remote, err := url.Parse(value)
		require.NoError(t, err)
		password, _ := remote.User.Password()
		assert.Equal(t, "x-token-auth", remote.User.Username())
		assert.Equal(t, bitbucketTestToken, password)
	})
}
