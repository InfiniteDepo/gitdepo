package method

import (
	"testing"

	auth_model "forgejo.org/models/auth"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGrantAdditionalScopes(t *testing.T) {
	tests := []struct {
		grantScopes    string
		expectedScopes string
	}{
		{"openid profile email", ""},
		{"openid profile email groups", ""},
		{"openid profile email all", "all"},
		{"openid profile email read:user all", "read:user,all"},
		{"openid profile email groups read:user", "read:user"},
		{"read:user read:repository", "read:user,read:repository"},
		{"read:user write:issue public-only", "read:user,write:issue,public-only"},
		{"openid profile email read:user", "read:user"},
		{"openid code:read pull_request:manage", "code:read,pull_request:manage"},
		{"openid commit_status:manage code:admin", ""},
		{"read:invalid_scope", ""},
		{"read:invalid_scope,write:scope_invalid,just-plain-wrong", ""},
	}

	for _, test := range tests {
		t.Run(test.grantScopes, func(t *testing.T) {
			result := grantAdditionalScopes(test.grantScopes)
			assert.Equal(t, test.expectedScopes, result)
		})
	}
}

func TestGrantScope(t *testing.T) {
	assert.Equal(t, auth_model.AccessTokenScope("code:read"), GrantScope(&auth_model.OAuth2Grant{Scope: "openid code:read"}))
	assert.Equal(t, auth_model.AccessTokenScopeAll, GrantScope(&auth_model.OAuth2Grant{Scope: "openid"}))
	assert.Equal(t, auth_model.AccessTokenScopeAll, GrantScope(&auth_model.OAuth2Grant{Scope: "openid profile email"}))
	assert.Equal(t, auth_model.AccessTokenScope("code:read"), GrantScope(&auth_model.OAuth2Grant{Scope: "openid code:read code:admin"}))

	// a grant whose API scopes are all invalid grants nothing, not every scope or the MCP defaults
	for _, scope := range []string{"commit_status:manage", "openid code:admin", "code:admin read:nothing", "read:"} {
		assert.Equal(t, auth_model.AccessTokenScope(""), GrantScope(&auth_model.OAuth2Grant{Scope: scope}), scope)
		assert.Equal(t, auth_model.AccessTokenScope(""), GrantScope(&auth_model.OAuth2Grant{Scope: scope, Resource: "https://example.com/mcp"}), scope)
	}
	has, err := GrantScope(&auth_model.OAuth2Grant{Scope: "openid code:admin"}).HasScope(auth_model.AccessTokenScopeReadUser)
	require.NoError(t, err)
	assert.False(t, has)
}
