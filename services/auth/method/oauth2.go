// Copyright 2014 The Gogs Authors. All rights reserved.
// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package method

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	auth_model "forgejo.org/models/auth"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/log"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/setting"
	"forgejo.org/services/auth"
	"forgejo.org/services/auth/source/oauth2"
)

// Ensure the struct implements the interface.
var (
	_ auth.Method = &OAuth2{}
)

// GrantAPIScopes returns the API scopes a grant's scope names, comma-separated; "" when it names none (openid,
// offline_access, …), which for an API grant means every scope.
func GrantAPIScopes(grantScopes string) string {
	return grantAdditionalScopes(grantScopes)
}

// GrantScope is the access token scope of a grant's tokens. A grant that names API scopes (resource:level) of which
// none is valid, e.g. a misspelled one, grants nothing.
func GrantScope(grant *auth_model.OAuth2Grant) auth_model.AccessTokenScope {
	if grantScopes := grantAdditionalScopes(grant.Scope); grantScopes != "" {
		return auth_model.AccessTokenScope(grantScopes)
	} else if strings.Contains(grant.Scope, ":") {
		return ""
	} else if grant.Resource != "" {
		// an MCP grant never means every scope
		return auth_model.AccessTokenScope(strings.Join(auth.MCPDefaultScopes, ","))
	}
	return auth_model.AccessTokenScopeAll // fallback to all
}

// grantAdditionalScopes returns valid scopes coming from grant
func grantAdditionalScopes(grantScopes string) string {
	// scopes_supported from templates/user/auth/oidc_wellknown.tmpl
	scopesSupported := []string{
		"openid",
		"profile",
		"email",
		"groups",
	}

	var apiTokenScopes []string
	for apiTokenScope := range strings.SplitSeq(grantScopes, " ") {
		if slices.Index(scopesSupported, apiTokenScope) == -1 {
			apiTokenScopes = append(apiTokenScopes, apiTokenScope)
		}
	}

	if len(apiTokenScopes) == 0 {
		return ""
	}

	var additionalGrantScopes []string
	allScopes := auth_model.AccessTokenScope("all")

	for _, apiTokenScope := range apiTokenScopes {
		grantScope := auth_model.AccessTokenScope(apiTokenScope)
		if ok, _ := allScopes.HasScope(grantScope); ok {
			additionalGrantScopes = append(additionalGrantScopes, apiTokenScope)
		} else if apiTokenScope == "public-only" {
			additionalGrantScopes = append(additionalGrantScopes, apiTokenScope)
		}
	}
	if len(additionalGrantScopes) > 0 {
		return strings.Join(additionalGrantScopes, ",")
	}

	return ""
}

// OAuth2 implements the Auth interface and authenticates requests (API requests only) by looking for an OAuth token in
// query parameters or the "Authorization" header.
type OAuth2 struct{}

func (o *OAuth2) Verify(req *http.Request, w http.ResponseWriter, _ auth.SessionStore) auth.MethodOutput {
	if !setting.OAuth2.Enabled {
		return &auth.AuthenticationNotAttempted{}
	}

	mcp := auth.IsMCPRequest(req.Context())
	maybeAuthToken := o.getTokenFromRequest(req)
	if mcp {
		// MCP tokens are sent in the Authorization header only, never in the query (MCP authorization)
		maybeAuthToken = tokenFromAuthorizationBearer(req)
	}
	if !maybeAuthToken.Has() {
		return &auth.AuthenticationNotAttempted{}
	}
	_, authToken := maybeAuthToken.Get()

	var token oauth2.Token
	_, err := oauth2.DefaultVerifier.ParseWithClaims(authToken, &token)
	if err != nil {
		log.Trace("oauth2.DefaultVerifier.ParseWithClaims: %v", err)
		return &auth.AuthenticationAttemptedIncorrectCredential{Error: err}
	}

	// a token issued for the MCP resource (RFC 8707) is used only there, and MCP takes no other OAuth2 token
	if len(token.Audience) > 1 || (len(token.Audience) == 1 && !auth.IsMCPResource(token.Audience[0])) {
		return &auth.AuthenticationAttemptedIncorrectCredential{Error: errors.New("oauth2 token issued for another resource")}
	}
	if mcp != (len(token.Audience) == 1) {
		if mcp {
			return &auth.AuthenticationAttemptedIncorrectCredential{Error: errors.New("oauth2 token not issued for the MCP resource")}
		}
		return &auth.AuthenticationAttemptedIncorrectCredential{Error: errors.New("oauth2 token issued for the MCP resource")}
	}

	var grant *auth_model.OAuth2Grant
	if grant, err = auth_model.GetOAuth2GrantByID(req.Context(), token.GrantID); err != nil {
		return &auth.AuthenticationError{Error: fmt.Errorf("oauth2 GetOAuth2GrantByID: %w", err)}
	} else if grant == nil {
		return &auth.AuthenticationAttemptedIncorrectCredential{Error: errors.New("oauth2 grant not found or revoked")}
	}
	if token.Type != oauth2.TypeAccessToken {
		return &auth.AuthenticationAttemptedIncorrectCredential{Error: errors.New("token was not an oauth2 access token")}
	}
	if token.ExpiresAt.Before(time.Now()) || token.IssuedAt.After(time.Now()) {
		return &auth.AuthenticationAttemptedIncorrectCredential{Error: errors.New("token was expired")}
	}
	// the grant decides the resource: a token of an MCP grant must carry its audience, and the other way round
	if (grant.Resource != "") != (len(token.Audience) == 1) || (grant.Resource != "" && grant.Resource != token.Audience[0]) {
		return &auth.AuthenticationAttemptedIncorrectCredential{Error: errors.New("oauth2 token audience is not its grant's resource")}
	}
	if grant.UserID == 0 {
		return &auth.AuthenticationError{Error: errors.New("oauth2 invalid grant user id")}
	}

	grantScopes := grantAdditionalScopes(grant.Scope)
	accessTokenScope := optional.Some(GrantScope(grant))

	user, err := user_model.GetPossibleUserByID(req.Context(), grant.UserID)
	if err != nil {
		if !user_model.IsErrUserNotExist(err) {
			return &auth.AuthenticationError{Error: fmt.Errorf("oauth2 GetPossibleUserByID: %w", err)}
		}
		return &auth.AuthenticationAttemptedIncorrectCredential{Error: errors.New("oauth2 grant owner does not exist")}
	}

	return &auth.AuthenticationSuccess{
		Result: &oAuth2JWTAuthenticationResult{
			user:        user,
			scope:       accessTokenScope,
			grantScopes: grantScopes,
			grantID:     grant.ID,
			appID:       grant.ApplicationID,
		},
	}
}

func (*OAuth2) getTokenFromRequest(req *http.Request) optional.Option[string] {
	if has, token := tokenFromForm(req).Get(); has {
		return optional.Some(token)
	}
	if has, token := tokenFromAuthorizationBasic(req).Get(); has {
		return optional.Some(token)
	}
	if has, token := tokenFromAuthorizationBearer(req).Get(); has {
		return optional.Some(token)
	}
	return optional.None[string]()
}
