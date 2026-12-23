// Copyright 2025 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"forgejo.org/modules/jwtx"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/web"
	web_types "forgejo.org/modules/web/types"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/services/auth"
	"forgejo.org/services/context"
)

type oidcRoutes struct {
	openIDConfiguration openIDConfiguration
}

type openIDConfiguration struct {
	Issuer                           string   `json:"issuer"`
	JwksURI                          string   `json:"jwks_uri"`
	SubjectTypesSupported            []string `json:"subject_types_supported"`
	ResponseTypesSupported           []string `json:"response_types_supported"`
	ClaimsSupported                  []string `json:"claims_supported"`
	IDTokenSigningAlgValuesSupported []string `json:"id_token_signing_alg_values_supported"`
	ScopesSupported                  []string `json:"scopes_supported"`
}

type oidcContextKeyType struct{}

var oidcContextKey = oidcContextKeyType{}

type OIDCContext struct {
	*context.Base
}

func InitOIDC() error {
	return actions_service.InitIDTokenKeys()
}

func init() {
	web.RegisterResponseStatusProvider[*OIDCContext](func(req *http.Request) web_types.ResponseStatusProvider {
		return req.Context().Value(oidcContextKey).(*OIDCContext)
	})
	auth.RegisterInternalIssuer("api/actions", internalIssuer{})
}

func OIDCContexter() func(next http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
			base, baseCleanUp := context.NewBaseContext(resp, req)
			defer baseCleanUp()

			ctx := &OIDCContext{Base: base}
			ctx.AppendContextValue(oidcContextKey, ctx)

			next.ServeHTTP(ctx.Resp, ctx.Req)
		})
	}
}

func OIDCRoutes(prefix string) *web.Route {
	m := web.NewRoute()

	prefix = strings.TrimPrefix(prefix, "/")

	// Standard claims
	claimsSupported := []string{
		"sub",
		"aud",
		"exp",
		"iat",
		"iss",
		"nbf",
		"jti",
	}

	// Add custom claims by iterating over [actions_service.IDTokenCustomClaims]
	// and inspecting the names of the json struct tags
	rt := reflect.TypeFor[actions_service.IDTokenCustomClaims]()

	for f := range rt.Fields() {
		v, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if v == "" || v == "-" {
			continue
		}

		claimsSupported = append(claimsSupported, v)
	}

	o := &oidcRoutes{
		openIDConfiguration: openIDConfiguration{
			Issuer:                 setting.AppURL + prefix,
			JwksURI:                setting.AppURL + prefix + "/.well-known/keys",
			SubjectTypesSupported:  []string{"public"},
			ResponseTypesSupported: []string{"id_token"},
			ClaimsSupported:        claimsSupported,
			ScopesSupported:        []string{"openid"},
		},
	}

	m.Group("", func() {
		m.Get("/keys", o.keys)
		m.Get("/openid-configuration", o.configuration)
	}, OIDCContexter())

	return m
}

func (o *oidcRoutes) configuration(ctx *OIDCContext) {
	set, err := actions_service.IDTokenKeys()
	if err != nil {
		log.Error("IDTokenKeys: %v", err)
		ctx.Error(http.StatusInternalServerError, "Error reading the signing keys")
		return
	}
	config := o.openIDConfiguration
	for _, key := range set.Keys(time.Now()) {
		if alg := key.SigningMethod().Alg(); !slices.Contains(config.IDTokenSigningAlgValuesSupported, alg) {
			config.IDTokenSigningAlgValuesSupported = append(config.IDTokenSigningAlgValuesSupported, alg)
		}
	}
	ctx.JSON(http.StatusOK, config)
}

// keys publishes the current signing key and the rotated keys whose tokens may not have expired yet.
func (o *oidcRoutes) keys(ctx *OIDCContext) {
	set, err := actions_service.IDTokenKeys()
	if err != nil {
		log.Error("IDTokenKeys: %v", err)
		ctx.Error(http.StatusInternalServerError, "Error reading the signing keys")
		return
	}
	keys := set.Keys(time.Now())
	jwks := make([]map[string]string, 0, len(keys))
	for _, key := range keys {
		jwk, err := key.ToJWK()
		if err != nil {
			log.Error("ToJWK: %v", err)
			ctx.Error(http.StatusInternalServerError, "Error getting JWK")
			return
		}
		jwk["use"] = "sig"
		jwks = append(jwks, jwk)
	}
	ctx.JSON(http.StatusOK, map[string][]map[string]string{"keys": jwks})
}

// Register Actions OIDC as an internal issuer for authorized integrations.  This allows an authorized integration to
// have the value `urn:forgejo:authorized-integrations:actions` as an issuer, and perform JWT signature validation
// against the in-memory signing key defined in this module.
type internalIssuer struct{}

func (internalIssuer) IssuerPlaceholder() string {
	return "urn:forgejo:authorized-integrations:actions"
}

func (internalIssuer) SigningKey() jwtx.SigningKey {
	set, err := actions_service.IDTokenKeys()
	if err != nil {
		log.Error("IDTokenKeys: %v", err)
		return nil
	}
	return set.Signing(time.Now())
}

// SigningKeyByID returns the published key kid (the new one, the signing one or a rotated one that is not retired),
// or nil, so a token signed before a rotation is accepted until it expires.
func (internalIssuer) SigningKeyByID(kid string) jwtx.SigningKey {
	key, err := actions_service.IDTokenKey(kid)
	if err != nil {
		log.Error("IDTokenKey: %v", err)
		return nil
	}
	return key
}
