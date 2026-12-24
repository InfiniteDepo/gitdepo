// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package clientmetadata lets an OAuth client name itself by the https URL of its metadata document (OAuth Client ID
// Metadata Document, draft-ietf-oauth-client-id-metadata-document), as MCP clients do: no client registration and no
// Dynamic Client Registration. Such a client is public (no secret) and its tokens are always issued for the MCP
// resource.
package clientmetadata

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	"forgejo.org/modules/hostmatcher"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

const (
	// maxDocument is the most bytes read of a metadata document (the draft recommends 5 KB).
	maxDocument = 5 << 10
	// cacheTTL is how long a fetched document is used before it is fetched again.
	cacheTTL = 10 * time.Minute
	// maxRedirectURIs and maxNameLength bound what a document stores.
	maxRedirectURIs = 20
	maxNameLength   = 100
	maxURILength    = 2048
)

var (
	// fetchTimeout bounds a fetch, connection included.
	fetchTimeout = 5 * time.Second
	// AllowedHosts is the host policy of the fetch, checked on the resolved address when dialling; tests allow
	// loopback.
	AllowedHosts = hostmatcher.MatchBuiltinExternal
	// TLSClientConfig is the TLS configuration of the fetch; nil uses the system roots. Tests trust their server.
	TLSClientConfig *tls.Config
)

// ErrInvalid is the error of a client ID or a metadata document that can't be used; its text names the reason, never
// the document's content.
var ErrInvalid = util.NewInvalidArgumentErrorf("invalid client metadata document")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// IsClientID reports whether clientID names a metadata document; registered clients have UUIDs.
func IsClientID(clientID string) bool {
	return strings.HasPrefix(clientID, "https://")
}

// ValidateClientID checks the rules of a client ID URL: https, a host, a path other than "/", no dot segments, no
// userinfo, query or fragment.
func ValidateClientID(clientID string) (*url.URL, error) {
	if len(clientID) > maxURILength {
		return nil, invalid("the client ID is too long")
	}
	u, err := url.Parse(clientID)
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "":
		return nil, invalid("the client ID must be an https URL")
	case u.User != nil:
		return nil, invalid("the client ID must not hold user information")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(clientID, "?#"):
		return nil, invalid("the client ID must not have a query or fragment")
	case u.Path == "" || u.Path == "/":
		return nil, invalid("the client ID must have a path")
	}
	for seg := range strings.SplitSeq(u.EscapedPath(), "/") {
		if s, _ := url.PathUnescape(seg); s == "." || s == ".." {
			return nil, invalid("the client ID must not have dot segments")
		}
	}
	return u, nil
}

// document holds the properties gitdepo reads.
type document struct {
	ClientID                 string   `json:"client_id"`
	ClientName               string   `json:"client_name"`
	RedirectURIs             []string `json:"redirect_uris"`
	GrantTypes               []string `json:"grant_types"`
	ResponseTypes            []string `json:"response_types"`
	TokenEndpointAuthMethod  string   `json:"token_endpoint_auth_method"`
	TokenEndpointAuthMethods []string `json:"token_endpoint_auth_methods_supported"`
}

// parse checks a document fetched from clientID and returns its name and redirect URIs.
func parse(clientID, host string, body []byte) (name string, redirectURIs []string, err error) {
	var keys map[string]any
	var doc document
	if json.Unmarshal(body, &keys) != nil || keys == nil || json.Unmarshal(body, &doc) != nil {
		return "", nil, invalid("the document is not a JSON object of client metadata")
	}
	if doc.ClientID != clientID {
		return "", nil, invalid("the document's client_id is not the URL it was fetched from")
	}
	has := func(k string) bool { _, ok := keys[k]; return ok }
	if has("client_secret") || has("client_secret_expires_at") {
		return "", nil, invalid("the document must not hold a client secret")
	}
	if has("jwks") && has("jwks_uri") {
		return "", nil, invalid("the document must not have both jwks and jwks_uri")
	}
	methods := doc.TokenEndpointAuthMethods
	if methods == nil {
		methods = []string{"none"}
		if doc.TokenEndpointAuthMethod != "" {
			methods = []string{doc.TokenEndpointAuthMethod}
		}
	} else if doc.TokenEndpointAuthMethod != "" && !slices.Contains(methods, doc.TokenEndpointAuthMethod) {
		return "", nil, invalid("token_endpoint_auth_method is not one of token_endpoint_auth_methods_supported")
	}
	if !slices.Contains(methods, "none") {
		return "", nil, invalid("the client must support the token endpoint authentication method none")
	}
	if doc.GrantTypes != nil && !slices.Contains(doc.GrantTypes, "authorization_code") {
		return "", nil, invalid("the client must use the authorization_code grant")
	}
	if doc.ResponseTypes != nil && !slices.Contains(doc.ResponseTypes, "code") {
		return "", nil, invalid("the client must use the code response type")
	}
	if len(doc.RedirectURIs) == 0 || len(doc.RedirectURIs) > maxRedirectURIs {
		return "", nil, invalid("the document must list 1 to %d redirect_uris", maxRedirectURIs)
	}
	for _, r := range doc.RedirectURIs {
		if err := validateRedirectURI(r); err != nil {
			return "", nil, err
		}
	}
	// shown next to other text: no control, bidirectional or zero-width characters
	name = strings.TrimSpace(util.StripFormatting(util.StripControl(doc.ClientName)))
	if len([]rune(name)) > maxNameLength {
		name = string([]rune(name)[:maxNameLength])
	}
	if name == "" {
		name = host
	}
	return name, doc.RedirectURIs, nil
}

// validateRedirectURI allows https URLs and http URLs of a loopback host (a native app's local listener).
func validateRedirectURI(r string) error {
	u, err := url.Parse(r)
	if err != nil || len(r) > maxURILength || u.Host == "" || u.User != nil || u.Fragment != "" || strings.Contains(r, "#") {
		return invalid("a redirect URI is not an absolute URL without user information and fragment")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if h := u.Hostname(); h == "localhost" || net.ParseIP(h).IsLoopback() {
			return nil
		}
	}
	return invalid("a redirect URI must use https, or http on a loopback address")
}

// fetch reads the document at u: GET, no redirects, no proxy, only to hosts the policy allows (checked on the
// resolved address, so a name that points to an internal address is refused), at most maxDocument bytes and
// fetchTimeout.
func fetch(ctx context.Context, u *url.URL) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	client := &http.Client{
		Transport: &http.Transport{
			DialContext:         hostmatcher.NewDialContext("client_metadata", hostmatcher.ParseHostMatchList("client_metadata", AllowedHosts), nil, nil),
			TLSClientConfig:     TLSClientConfig,
			TLSHandshakeTimeout: fetchTimeout,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, invalid("the client ID can't be fetched")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, invalid("fetching the document timed out")
		}
		return nil, invalid("the document could not be fetched")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, invalid("fetching the document answered %d, not 200", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocument+1))
	if err != nil {
		return nil, invalid("the document could not be read")
	}
	if len(body) > maxDocument {
		return nil, invalid("the document is larger than %d bytes", maxDocument)
	}
	return body, nil
}

// Application returns the OAuth2 application of the metadata document clientID for the user doerID: the stored one if
// it was fetched less than cacheTTL ago, else the document is fetched (within the user's fetch limits) and checked
// again and the application stored with its name and redirect URIs. A document that can't be fetched or used is never
// stored, so an error is never cached.
func Application(ctx context.Context, doerID int64, clientID string) (*auth_model.OAuth2Application, error) {
	u, err := ValidateClientID(clientID)
	if err != nil {
		return nil, err
	}
	if hosts := setting.OAuth2.ClientIDMetadataDocumentHosts; hosts != "" &&
		!hostmatcher.ParseSimpleMatchList("oauth2.CLIENT_ID_METADATA_DOCUMENT_HOSTS", hosts).MatchHostName(u.Hostname()) {
		return nil, invalid("clients of this host are not allowed here")
	}
	app, err := auth_model.GetOAuth2ApplicationByClientID(ctx, clientID)
	if err != nil && !auth_model.IsErrOauthClientIDInvalid(err) {
		return nil, err
	}
	if app != nil && app.UpdatedUnix.AddDuration(cacheTTL) > timeutil.TimeStampNow() {
		return app, nil
	}
	release, err := UserFetches.take(doerID, time.Now())
	if err != nil {
		return nil, err
	}
	body, err := fetch(ctx, u)
	release()
	if err != nil {
		return nil, err
	}
	name, redirectURIs, err := parse(clientID, u.Host, body)
	if err != nil {
		return nil, err
	}
	if app == nil {
		app = &auth_model.OAuth2Application{Name: name, ClientID: clientID, RedirectURIs: redirectURIs}
		if err := db.Insert(ctx, app); err == nil {
			return app, nil
		}
		// another request stored it meanwhile
		if app, err = auth_model.GetOAuth2ApplicationByClientID(ctx, clientID); err != nil {
			return nil, err
		}
	}
	app.Name, app.RedirectURIs, app.ConfidentialClient = name, redirectURIs, false
	if _, err := db.GetEngine(ctx).ID(app.ID).Cols("name", "redirect_uris", "confidential_client").Update(app); err != nil {
		return nil, err
	}
	return app, nil
}

// DeleteUnused removes the metadata document clients that have no grant and weren't fetched for olderThan, so the
// clients signed-in users merely named don't pile up. A client in use keeps its row (it holds the grants). Each one
// is deleted, and recorded as credential.oauth2_app.deleted, by auth_model.DeleteOAuth2Application, after its
// conditions are checked again in that transaction.
func DeleteUnused(ctx context.Context, olderThan time.Duration) (int64, error) {
	unused := func() builder.Cond {
		return builder.Like{"client_id", "https://%"}.
			And(builder.Lt{"updated_unix": timeutil.TimeStampNow().AddDuration(-olderThan)}).
			And(builder.NotExists(builder.Select("1").From("oauth2_grant").Where(builder.Expr("oauth2_grant.application_id = oauth2_application.id"))))
	}
	var ids []int64
	if err := db.GetEngine(ctx).Table("oauth2_application").Where(unused()).Cols("id").Find(&ids); err != nil {
		return 0, err
	}
	var removed int64
	for _, id := range ids {
		err := db.WithTx(ctx, func(ctx context.Context) error {
			if still, err := db.GetEngine(ctx).Table("oauth2_application").Where(unused().And(builder.Eq{"id": id})).Exist(); err != nil || !still {
				return err
			}
			removed++
			return auth_model.DeleteOAuth2Application(ctx, id, 0)
		})
		if err != nil {
			return removed, err
		}
	}
	return removed, nil
}
