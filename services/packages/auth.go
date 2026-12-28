// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/httplib"
	"forgejo.org/modules/log"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/services/auth"
	"forgejo.org/services/authz"

	"github.com/golang-jwt/jwt/v5"
)

// RepoLimit is what a credential's repository limit leaves of package access. Packages belong to an owner, not to a
// repository, so only a credential that covers every repository reaches them (as AccessToken.PackageAccessMode has it
// for the tokens of an organization), and none that is limited has a site admin's access.
type RepoLimit int

const (
	RepoLimitNone       RepoLimit = iota // covers every repository
	RepoLimitPublicOnly                  // public only: reads the packages of public owners
	RepoLimitNoAccess                    // selected repositories, or a limit that isn't known here
)

// CredentialRepoLimit is the RepoLimit of the request's credential. A login token (Conan, container) has no reducer
// and carries public-only in its scope; none is made from a credential with RepoLimitNoAccess, nor from one that is
// public-only without its scope saying so (see CarriesRepoLimit).
func CredentialRepoLimit(ar auth.AuthenticationResult) RepoLimit {
	if has, scope := ar.Scope().Get(); has {
		if publicOnly, err := scope.PublicOnly(); err != nil {
			return RepoLimitNoAccess
		} else if publicOnly {
			return RepoLimitPublicOnly
		}
	}
	switch ar.Reducer().(type) {
	case nil, *authz.AllAccessAuthorizationReducer:
		return RepoLimitNone
	case *authz.PublicReposAuthorizationReducer:
		return RepoLimitPublicOnly
	}
	return RepoLimitNoAccess
}

// CarriesRepoLimit reports whether a login token made from the credential keeps its repository limit: the token
// carries only the scope, so the credential has no limit or its scope names public-only.
func CarriesRepoLimit(ar auth.AuthenticationResult) bool {
	switch CredentialRepoLimit(ar) {
	case RepoLimitNone:
		return true
	case RepoLimitPublicOnly:
		has, scope := ar.Scope().Get()
		publicOnly, err := scope.PublicOnly()
		return has && err == nil && publicOnly
	}
	return false
}

// IsScopelessToken reports a token credential (or a login token made from one) that names no scope at all. Every
// token names one, so it is refused rather than read as "every scope".
func IsScopelessToken(ar auth.AuthenticationResult) bool {
	if ar.Scope().Has() {
		return false
	}
	switch ar.Credential().Type {
	case audit_model.CredentialAccessToken, audit_model.CredentialOAuth2Grant, audit_model.CredentialAuthorizedIntegration:
		return true
	}
	return false
}

type packageClaims struct {
	jwt.RegisteredClaims
	UserID int64
	Scope  auth_model.AccessTokenScope
	Cred   string `json:"cred,omitempty"` // "type:id" of the credential the token was minted with (audit log only)
	// RotatedUnix of the access token the JWT was minted with (the identity UserID, or a user's own token): the JWT
	// is good only until that token is rotated or regenerated
	Rotated timeutil.TimeStamp `json:"rot,omitempty"`
}

func CreateAuthorizationToken(ctx context.Context, u *user_model.User, scope auth_model.AccessTokenScope, maxExpiry optional.Option[timeutil.TimeStamp], cred audit_model.Credential) (string, error) {
	now := time.Now()

	// Don't allow package registry authentication to create a credential that exceeds the lifetime of whatever
	// credential was used to authenticate; cap it at the incoming credential's expiry.
	expiry := now.Add(24 * time.Hour)
	if has, maxExp := maxExpiry.Get(); has && expiry.Unix() > maxExp.AsTime().Unix() {
		expiry = maxExp.AsTime()
	}

	claims := packageClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(expiry),
			NotBefore: jwt.NewNumericDate(now),
		},
		UserID: u.ID,
		Scope:  scope,
		Cred:   audit_model.CredentialClaim(cred),
	}
	if u.IsAccessTokenBot() {
		claims.Rotated = u.BotToken.RotatedUnix
	} else if cred.Type == audit_model.CredentialAccessToken {
		if _, err := db.GetEngine(ctx).Table(&auth_model.AccessToken{}).Where("id = ?", cred.ID).Cols("rotated_unix").Get(&claims.Rotated); err != nil {
			return "", err
		}
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	tokenString, err := token.SignedString(setting.GetGeneralTokenSigningSecret())
	if err != nil {
		return "", err
	}

	return tokenString, nil
}

// ParseAuthorizationToken returns the user ID, scope, credential claim, rotation claim (see LoginTokenRefusal) and
// expiry of the request's package token; the user ID is 0 without one.
func ParseAuthorizationToken(req *http.Request) (int64, auth_model.AccessTokenScope, string, timeutil.TimeStamp, timeutil.TimeStamp, error) {
	h := req.Header.Get("Authorization")
	if h == "" {
		return 0, "", "", 0, 0, nil
	}

	parts := strings.SplitN(h, " ", 2)
	if len(parts) != 2 {
		log.Error("split token failed: %s", h)
		return 0, "", "", 0, 0, errors.New("split token failed")
	}

	token, err := jwt.ParseWithClaims(parts[1], &packageClaims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return setting.GetGeneralTokenSigningSecret(), nil
	})
	if err != nil {
		return 0, "", "", 0, 0, err
	}

	c, ok := token.Claims.(*packageClaims)
	if !token.Valid || !ok {
		return 0, "", "", 0, 0, errors.New("invalid token claim")
	}

	var expires timeutil.TimeStamp
	if c.ExpiresAt != nil {
		expires = timeutil.TimeStamp(c.ExpiresAt.Unix())
	}
	return c.UserID, c.Scope, c.Cred, c.Rotated, expires, nil
}

// LoginTokenRefusal tells why a package JWT resolved to u may no longer be used, nil if it may. For an access token
// identity its token must still be usable (a JWT outlives a disable), be the secret the JWT was minted from (rotated
// is the JWT's rotation claim) and allow the client's address (a JWT travels). Any other JWT doesn't outlive the
// credential it was minted with (cred, its credential claim): see sourceRefusal.
func LoginTokenRefusal(req *http.Request, u *user_model.User, scope auth_model.AccessTokenScope, cred string, rotated timeutil.TimeStamp) error {
	if !u.IsAccessTokenBot() {
		return sourceRefusal(req.Context(), u, scope, cred, rotated)
	}
	t := u.BotToken
	switch {
	case t.IsDisabled():
		return auth_model.ErrAccessTokenDisabled{TokenRef: t.Ref()}
	case !t.IsUsable():
		return errors.New("access token not usable")
	case t.RotatedUnix != rotated:
		return errors.New("access token rotated")
	case !t.AllowsIP(httplib.ClientIP(req)):
		return auth.ErrAccessTokenIPNotAllowed{TokenRef: t.Ref()}
	}
	return nil
}

// sourceRefusal is the one lookup of the credential a user's login token was minted with. A personal access token
// must still be there, unexpired and not regenerated since; an OAuth2 grant must still be there; an authorized
// integration must be unexpired and still what the JWT carries (its scope, every repository); the task of a job token
// must still run. A JWT without the claim, or made with another kind of credential (a password), has nothing to look
// up.
func sourceRefusal(ctx context.Context, u *user_model.User, scope auth_model.AccessTokenScope, claim string, rotated timeutil.TimeStamp) error {
	cred := audit_model.CredentialFromClaim(claim, u.ID)
	var has bool
	var err error
	switch cred.Type {
	case audit_model.CredentialAccessToken:
		t := &auth_model.AccessToken{}
		has, err = db.GetEngine(ctx).Where("id = ? AND uid = ?", cred.ID, u.ID).Get(t)
		has = has && t.IsUsable() && t.RotatedUnix == rotated
	case audit_model.CredentialOAuth2Grant:
		has, err = db.GetEngine(ctx).Where("id = ? AND user_id = ?", cred.ID, u.ID).Exist(&auth_model.OAuth2Grant{})
	case audit_model.CredentialAuthorizedIntegration:
		ai := &auth_model.AuthorizedIntegration{}
		has, err = db.GetEngine(ctx).Where("id = ? AND user_id = ?", cred.ID, u.ID).Get(ai)
		has = has && !ai.IsExpired() && ai.Scope == scope && ai.ResourceAllRepos
	case audit_model.CredentialActionsTask:
		has, err = db.GetEngine(ctx).Where("id = ? AND status = ?", cred.ID, actions_model.StatusRunning).Exist(&actions_model.ActionTask{})
	default:
		return nil
	}
	if err != nil {
		return fmt.Errorf("credential of the login token: %w", err)
	} else if !has {
		return fmt.Errorf("the %s the login token was made with is gone or has changed", cred.Type)
	}
	return nil
}
