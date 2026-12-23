// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package clientmetadata

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateClientID(t *testing.T) {
	for _, ok := range []string{
		"https://app.example.com/oauth/client.json",
		"https://app.example.com:8443/client",
		"https://app.example.com/a%2Fb",
	} {
		_, err := ValidateClientID(ok)
		require.NoError(t, err, ok)
	}
	for _, bad := range []string{
		"http://app.example.com/client.json",
		"https://app.example.com",
		"https://app.example.com/",
		"https://user:pw@app.example.com/client",
		"https://app.example.com/client?x=1",
		"https://app.example.com/client?",
		"https://app.example.com/client#f",
		"https://app.example.com/a/../client",
		"https://app.example.com/./client",
		"https://app.example.com/%2e%2e/client",
		"https:///client",
		"https://app.example.com/" + strings.Repeat("a", maxURILength),
	} {
		_, err := ValidateClientID(bad)
		require.ErrorIs(t, err, ErrInvalid, bad)
	}
}

func TestParse(t *testing.T) {
	const id = "https://app.example.com/client.json"
	doc := func(extra string) []byte {
		return []byte(`{"client_id":"` + id + `","client_name":"App","redirect_uris":["http://127.0.0.1:3000/cb","https://app.example.com/cb"]` + extra + `}`)
	}
	name, uris, err := parse(id, "app.example.com", doc(""))
	require.NoError(t, err)
	assert.Equal(t, "App", name)
	assert.Equal(t, []string{"http://127.0.0.1:3000/cb", "https://app.example.com/cb"}, uris)

	for _, ok := range []string{
		`,"token_endpoint_auth_method":"none"`,
		`,"token_endpoint_auth_methods_supported":["private_key_jwt","none"]`,
		`,"grant_types":["authorization_code","refresh_token"],"response_types":["code"]`,
		`,"jwks_uri":"https://app.example.com/jwks"`,
	} {
		_, _, err := parse(id, "app.example.com", doc(ok))
		require.NoError(t, err, ok)
	}

	name, _, err = parse(id, "app.example.com", []byte(`{"client_id":"`+id+`","client_name":"  \u001b[31mx`+strings.Repeat("y", 200)+`","redirect_uris":["https://a.example/cb"]}`))
	require.NoError(t, err)
	assert.Len(t, []rune(name), maxNameLength)
	assert.NotContains(t, name, "\x1b")
	name, _, err = parse(id, "app.example.com", []byte(`{"client_id":"`+id+`","redirect_uris":["https://a.example/cb"]}`))
	require.NoError(t, err)
	assert.Equal(t, "app.example.com", name, "a client without a name is named by its host")

	for reason, bad := range map[string][]byte{
		"not JSON":              []byte(`not json`),
		"not an object":         []byte(`["x"]`),
		"null":                  []byte(`null`),
		"other client_id":       []byte(`{"client_id":"https://app.example.com/other.json","redirect_uris":["https://a.example/cb"]}`),
		"client_id normalized":  []byte(`{"client_id":"https://APP.example.com/client.json","redirect_uris":["https://a.example/cb"]}`),
		"secret":                doc(`,"client_secret":"s"`),
		"null secret":           doc(`,"client_secret":null`),
		"secret expiry":         doc(`,"client_secret_expires_at":0`),
		"secret method":         doc(`,"token_endpoint_auth_method":"client_secret_basic"`),
		"secret methods":        doc(`,"token_endpoint_auth_methods_supported":["client_secret_post"]`),
		"method not in methods": doc(`,"token_endpoint_auth_method":"private_key_jwt","token_endpoint_auth_methods_supported":["none"]`),
		"both key sets":         doc(`,"jwks":{"keys":[]},"jwks_uri":"https://app.example.com/jwks"`),
		"no code grant":         doc(`,"grant_types":["client_credentials"]`),
		"no code response":      doc(`,"response_types":["token"]`),
		"no redirect URIs":      []byte(`{"client_id":"` + id + `"}`),
		"empty redirect URIs":   []byte(`{"client_id":"` + id + `","redirect_uris":[]}`),
		"http redirect":         []byte(`{"client_id":"` + id + `","redirect_uris":["http://app.example.com/cb"]}`),
		"custom scheme":         []byte(`{"client_id":"` + id + `","redirect_uris":["app://cb"]}`),
		"relative redirect":     []byte(`{"client_id":"` + id + `","redirect_uris":["/cb"]}`),
		"redirect fragment":     []byte(`{"client_id":"` + id + `","redirect_uris":["https://a.example/cb#x"]}`),
		"redirect userinfo":     []byte(`{"client_id":"` + id + `","redirect_uris":["https://u@a.example/cb"]}`),
		"too many redirects":    []byte(`{"client_id":"` + id + `","redirect_uris":["https://a.example/cb"` + strings.Repeat(`,"https://a.example/cb"`, maxRedirectURIs) + `]}`),
	} {
		_, _, err := parse(id, "app.example.com", bad)
		require.ErrorIs(t, err, ErrInvalid, reason)
	}
}

func TestFetch(t *testing.T) {
	slow := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			assert.Equal(t, "application/json", r.Header.Get("Accept"))
			_, _ = w.Write([]byte(`{"a":1}`))
		case "/limit":
			_, _ = w.Write([]byte(strings.Repeat("x", maxDocument)))
		case "/large":
			_, _ = w.Write([]byte(strings.Repeat("x", maxDocument+1)))
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/missing":
			http.NotFound(w, r)
		case "/slow":
			<-slow
		}
	}))
	defer srv.Close()
	defer close(slow) // before Close, which waits for the handlers
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	defer test.MockVariableValue(&TLSClientConfig, &tls.Config{RootCAs: pool})()
	defer test.MockVariableValue(&fetchTimeout, 300*time.Millisecond)()
	get := func(path string) ([]byte, error) {
		u, err := url.Parse(srv.URL + path)
		require.NoError(t, err)
		return fetch(t.Context(), u)
	}

	t.Run("a loopback address is refused", func(t *testing.T) {
		_, err := get("/ok")
		require.ErrorIs(t, err, ErrInvalid)
		assert.Contains(t, err.Error(), "could not be fetched")
	})

	defer test.MockVariableValue(&AllowedHosts, "loopback")()
	body, err := get("/ok")
	require.NoError(t, err)
	assert.JSONEq(t, `{"a":1}`, string(body))
	body, err = get("/limit")
	require.NoError(t, err)
	assert.Len(t, body, maxDocument)

	for path, reason := range map[string]string{
		"/large":    "larger than",
		"/redirect": "answered 302",
		"/missing":  "answered 404",
		"/slow":     "timed out",
	} {
		_, err := get(path)
		require.ErrorIs(t, err, ErrInvalid, path)
		assert.Contains(t, err.Error(), reason, path)
	}

	t.Run("an untrusted certificate is refused", func(t *testing.T) {
		defer test.MockVariableValue(&TLSClientConfig, nil)()
		_, err := get("/ok")
		require.ErrorIs(t, err, ErrInvalid)
	})
}

func TestFetchLimits(t *testing.T) {
	l := &fetchLimits{users: map[int64]*userFetchState{}}
	now := time.Now()
	for range fetchBurst {
		release, err := l.take(1, now)
		require.NoError(t, err)
		release()
	}
	_, err := l.take(1, now)
	require.ErrorIs(t, err, ErrTooManyFetches, "the burst is spent")
	release, err := l.take(2, now)
	require.NoError(t, err, "per user")
	release()
	release, err = l.take(1, now.Add(fetchRefill))
	require.NoError(t, err, "refilled")
	release()

	// at most maxRunningFetches at once
	held := []func(){}
	for range maxRunningFetches {
		r, err := l.take(3, now)
		require.NoError(t, err)
		held = append(held, r)
	}
	_, err = l.take(3, now)
	require.ErrorIs(t, err, ErrTooManyFetches)
	held[0]()
	r, err := l.take(3, now)
	require.NoError(t, err)
	r()
	held[1]()

	l.sweep(now.Add(2 * fetchBurst * fetchRefill))
	assert.Empty(t, l.users)
}

func TestParseStripsFormatting(t *testing.T) {
	const id = "https://app.example.com/client.json"
	name, _, err := parse(id, "app.example.com", []byte(`{"client_id":"`+id+`","client_name":"Ed`+"\u202e"+`itor`+"\u200b\ufeff\u2066"+`X","redirect_uris":["https://a.example/cb"]}`))
	require.NoError(t, err)
	assert.Equal(t, "EditorX", name)
}
