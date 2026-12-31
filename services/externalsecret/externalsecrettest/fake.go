// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package externalsecrettest is a fake of the Azure sign-in and Key Vault endpoints for tests.
package externalsecrettest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.org/modules/json"
	"forgejo.org/modules/test"
	"forgejo.org/services/externalsecret"
)

// VaultErrorText is in every error body of the fake: it must never reach a job, a page or the audit log.
const VaultErrorText = "FAKE-VAULT-ERROR-TEXT"

// Fake answers every host: POST /<tenant>/oauth2/v2.0/token and GET /secrets/<name>[/<version>].
type Fake struct {
	Server *httptest.Server

	mu                  sync.Mutex
	secrets             map[string]string // "<name>" (latest) or "<name>/<version>"
	forms               []url.Values      // sign-in requests
	gets                []string          // secret paths read
	status              int               // if set, the answer to every secret request
	delay               time.Duration     // how long a secret request takes
	reading, maxReading int               // secret requests being answered now, and the most at once
}

// SetDelay makes every secret request take d.
func (f *Fake) SetDelay(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delay = d
}

// MaxConcurrentGets returns the most secret requests that were being answered at once.
func (f *Fake) MaxConcurrentGets() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxReading
}

// ConcurrentGets returns the delayed secret requests being answered now: a request the client gave up on is
// still answered, and noted in Gets once its delay is over.
func (f *Fake) ConcurrentGets() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reading
}

// SetStatus makes every secret request answer status (0: the usual answers).
func (f *Fake) SetStatus(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

// New starts a fake and points externalsecret's outbound client at it until the test ends.
func New(t *testing.T) *Fake {
	f := &Fake{secrets: map[string]string{}}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Server.Close)
	pool := x509.NewCertPool()
	pool.AddCert(f.Server.Certificate())
	addr := f.Server.Listener.Addr().String()
	t.Cleanup(test.MockVariableValue(&externalsecret.Transport, http.RoundTripper(&http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "example.com"},
	})))
	return f
}

// Set stores a secret; version "" sets the latest.
func (f *Fake) Set(name, version, value string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := name
	if version != "" {
		key += "/" + version
	}
	f.secrets[key] = value
}

// SignIns returns the forms of the sign-in requests.
func (f *Fake) SignIns() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.forms...)
}

// Gets returns the paths of the secrets read.
func (f *Fake) Gets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.gets...)
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if delay := f.delay; delay > 0 && strings.HasPrefix(r.URL.Path, "/secrets/") {
		f.reading++
		f.maxReading = max(f.maxReading, f.reading)
		f.mu.Unlock()
		time.Sleep(delay)
		f.mu.Lock()
		f.reading--
	}
	defer f.mu.Unlock()
	fail := func(status int) {
		if status/100 == 3 {
			w.Header().Set("Location", "/secrets/redirected")
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"code":"x","message":"` + VaultErrorText + `"}}`))
	}
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/oauth2/v2.0/token") {
		_ = r.ParseForm()
		f.forms = append(f.forms, r.PostForm)
		if r.PostForm.Get("client_secret") == "wrong" {
			fail(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "fake-token", "token_type": "Bearer", "expires_in": 3600})
		return
	}
	name, ok := strings.CutPrefix(r.URL.Path, "/secrets/")
	if r.Method != http.MethodGet || !ok || r.URL.Query().Get("api-version") == "" {
		fail(http.StatusBadRequest)
		return
	}
	f.gets = append(f.gets, name)
	if r.Header.Get("Authorization") != "Bearer fake-token" {
		fail(http.StatusUnauthorized)
		return
	}
	if f.status != 0 {
		fail(f.status)
		return
	}
	v, ok := f.secrets[name]
	if !ok {
		fail(http.StatusNotFound)
		return
	}
	version := "0123456789abcdef0123456789abcdef"
	if _, ver, ok := strings.Cut(name, "/"); ok {
		version = ver
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"value": v, "id": "https://" + r.Host + "/secrets/" + strings.Split(name, "/")[0] + "/" + version})
}
