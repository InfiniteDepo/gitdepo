// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package packages

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/httplib"
	"forgejo.org/modules/log"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/services/auth"

	"github.com/golang-jwt/jwt/v5"
)

type packageClaims struct {
	jwt.RegisteredClaims
	UserID int64
	Scope  auth_model.AccessTokenScope
	Cred   string `json:"cred,omitempty"` // "type:id" of the credential the token was minted with (audit log only)
}

func CreateAuthorizationToken(u *user_model.User, scope auth_model.AccessTokenScope, maxExpiry optional.Option[timeutil.TimeStamp], cred audit_model.Credential) (string, error) {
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
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	tokenString, err := token.SignedString(setting.GetGeneralTokenSigningSecret())
	if err != nil {
		return "", err
	}

	return tokenString, nil
}

func ParseAuthorizationToken(req *http.Request) (int64, auth_model.AccessTokenScope, string, error) {
	h := req.Header.Get("Authorization")
	if h == "" {
		return 0, "", "", nil
	}

	parts := strings.SplitN(h, " ", 2)
	if len(parts) != 2 {
		log.Error("split token failed: %s", h)
		return 0, "", "", errors.New("split token failed")
	}

	token, err := jwt.ParseWithClaims(parts[1], &packageClaims{}, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return setting.GetGeneralTokenSigningSecret(), nil
	})
	if err != nil {
		return 0, "", "", err
	}

	c, ok := token.Claims.(*packageClaims)
	if !token.Valid || !ok {
		return 0, "", "", errors.New("invalid token claim")
	}

	return c.UserID, c.Scope, c.Cred, nil
}

// TokenBotRefusal tells why a package JWT resolved to u may no longer be used, nil if it may. For an access token
// identity its token must still be usable (a JWT outlives a disable) and allow the client's address (a JWT travels).
func TokenBotRefusal(req *http.Request, u *user_model.User) error {
	if !u.IsAccessTokenBot() {
		return nil
	}
	t := u.BotToken
	switch {
	case t.IsDisabled():
		return auth_model.ErrAccessTokenDisabled{ID: t.ID, Name: t.Name}
	case !t.IsUsable():
		return errors.New("access token not usable")
	case !t.AllowsIP(httplib.ClientIP(req)):
		return auth.ErrAccessTokenIPNotAllowed{ID: t.ID, Name: t.Name}
	}
	return nil
}
