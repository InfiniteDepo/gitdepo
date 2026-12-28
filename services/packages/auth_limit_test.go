// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package packages

import (
	"testing"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/optional"
	"forgejo.org/services/auth"
	"forgejo.org/services/authz"

	"github.com/stretchr/testify/assert"
)

type limitResult struct {
	*auth.BaseAuthenticationResult
	scope   optional.Option[auth_model.AccessTokenScope]
	reducer authz.AuthorizationReducer
	cred    string
}

func (*limitResult) User() *user_model.User { return nil }

func (r *limitResult) Scope() optional.Option[auth_model.AccessTokenScope] { return r.scope }

func (r *limitResult) Reducer() authz.AuthorizationReducer { return r.reducer }

func (r *limitResult) Credential() audit_model.Credential {
	return audit_model.Credential{Type: r.cred}
}

func TestCredentialRepoLimit(t *testing.T) {
	none := optional.None[auth_model.AccessTokenScope]()
	scope := optional.Some[auth_model.AccessTokenScope]
	for name, tc := range map[string]struct {
		result limitResult
		limit  RepoLimit
	}{
		"password":                     {limitResult{scope: none}, RepoLimitNone},
		"token of every repository":    {limitResult{scope: scope("write:package"), reducer: &authz.AllAccessAuthorizationReducer{}}, RepoLimitNone},
		"login token":                  {limitResult{scope: scope("write:package")}, RepoLimitNone},
		"public-only token":            {limitResult{scope: scope("public-only,write:package"), reducer: &authz.PublicReposAuthorizationReducer{}}, RepoLimitPublicOnly},
		"public-only login token":      {limitResult{scope: scope("public-only,write:package")}, RepoLimitPublicOnly},
		"public reducer alone":         {limitResult{scope: none, reducer: &authz.PublicReposAuthorizationReducer{}}, RepoLimitPublicOnly},
		"selected repositories":        {limitResult{scope: scope("write:package"), reducer: &authz.SpecificReposAuthorizationReducer{}}, RepoLimitNoAccess},
		"selected, no scope":           {limitResult{scope: none, reducer: &authz.SpecificReposAuthorizationReducer{}}, RepoLimitNoAccess},
		"a reducer that isn't known":   {limitResult{scope: scope("write:package"), reducer: authz.NewMockAuthorizationReducer(t)}, RepoLimitNoAccess},
		"a scope that can't be parsed": {limitResult{scope: scope("no-such-scope"), reducer: &authz.AllAccessAuthorizationReducer{}}, RepoLimitNoAccess},
	} {
		assert.Equal(t, tc.limit, CredentialRepoLimit(&tc.result), name)
	}
}

func TestIsScopelessToken(t *testing.T) {
	none := optional.None[auth_model.AccessTokenScope]()
	for _, typ := range []string{audit_model.CredentialAccessToken, audit_model.CredentialOAuth2Grant, audit_model.CredentialAuthorizedIntegration} {
		assert.True(t, IsScopelessToken(&limitResult{scope: none, cred: typ}), typ)
		assert.False(t, IsScopelessToken(&limitResult{scope: optional.Some(auth_model.AccessTokenScope("")), cred: typ}), typ)
	}
	for _, typ := range []string{audit_model.CredentialPassword, audit_model.CredentialSession, audit_model.CredentialActionsTask, audit_model.CredentialReverseProxy, audit_model.CredentialChefKey, audit_model.CredentialUnknown, ""} {
		assert.False(t, IsScopelessToken(&limitResult{scope: none, cred: typ}), typ)
	}
}

// A login token carries only the scope, so it is made only when that keeps the credential's repository limit.
func TestCarriesRepoLimit(t *testing.T) {
	none := optional.None[auth_model.AccessTokenScope]()
	scope := optional.Some[auth_model.AccessTokenScope]
	for name, tc := range map[string]struct {
		result  limitResult
		carries bool
	}{
		"password":                                    {limitResult{scope: none}, true},
		"token of every repository":                   {limitResult{scope: scope("write:package"), reducer: &authz.AllAccessAuthorizationReducer{}}, true},
		"public-only token":                           {limitResult{scope: scope("public-only,write:package"), reducer: &authz.PublicReposAuthorizationReducer{}}, true},
		"public-only login token":                     {limitResult{scope: scope("public-only,write:package")}, true},
		"public reducer alone":                        {limitResult{scope: none, reducer: &authz.PublicReposAuthorizationReducer{}}, false},
		"public reducer, a scope without public-only": {limitResult{scope: scope("write:package"), reducer: &authz.PublicReposAuthorizationReducer{}}, false},
		"selected repositories":                       {limitResult{scope: scope("write:package"), reducer: &authz.SpecificReposAuthorizationReducer{}}, false},
		"a scope that can't be parsed":                {limitResult{scope: scope("no-such-scope"), reducer: &authz.AllAccessAuthorizationReducer{}}, false},
	} {
		assert.Equal(t, tc.carries, CarriesRepoLimit(&tc.result), name)
	}
}
