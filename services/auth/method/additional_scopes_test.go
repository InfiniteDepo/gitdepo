package method

import (
	"testing"

	auth_model "forgejo.org/models/auth"

	"github.com/stretchr/testify/assert"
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
}
