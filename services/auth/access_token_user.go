// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package auth

import (
	"fmt"
	"net/http"

	auth_model "forgejo.org/models/auth"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/httplib"
)

// AccessTokenUser returns who a valid access token acts as: the user of a personal access token, or the identity of
// a token of an organization, a project or a repository. The latter is refused (a CredentialOwnerError, as the token
// matched) when its scopes or permission are not allowed for such a token, whatever was stored, or when req's client
// address is outside its IP allow-list (an unknown or ambiguous address is outside any list).
func AccessTokenUser(req *http.Request, token *auth_model.AccessToken) (*user_model.User, error) {
	ctx := req.Context()
	if token.IsOwnedByUser() {
		return user_model.GetUserByID(ctx, token.UID)
	}
	if err := auth_model.ValidateOwnedTokenScope(token.Scope); err != nil {
		return nil, &CredentialOwnerError{Err: fmt.Errorf("access token %q: %w", token.Name, err)}
	}
	if err := auth_model.ValidateOwnedTokenMode(token.Mode); err != nil {
		return nil, &CredentialOwnerError{Err: fmt.Errorf("access token %q: %w", token.Name, err)}
	}
	if !token.AllowsIP(httplib.ClientIP(req)) {
		return nil, &CredentialOwnerError{Err: ErrAccessTokenIPNotAllowed{ID: token.ID, Name: token.Name}}
	}
	return user_model.NewAccessTokenBot(token), nil
}

// ErrAccessTokenIPNotAllowed refuses a token used from an address outside its IP allow-list.
type ErrAccessTokenIPNotAllowed struct {
	ID   int64
	Name string
}

func (err ErrAccessTokenIPNotAllowed) Error() string {
	return fmt.Sprintf("access token %q: client address not allowed", err.Name)
}

// TokenUseIP is the client address a token's last use records: "" when it can't be parsed or a trusted proxy sent
// disagreeing headers (the address may be one the client chose), as httplib.ClientIP decides.
func TokenUseIP(req *http.Request) string {
	if ip := httplib.ClientIP(req); ip.IsValid() {
		return ip.Unmap().String()
	}
	return ""
}
