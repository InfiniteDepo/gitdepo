// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package asymkey

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"forgejo.org/modules/hostmatcher"
	"forgejo.org/modules/setting"
)

var errCertRevoked = errors.New("certificate revoked")

// crlFailureTTL is how long a failed CRL download is remembered, so a page of commits doesn't wait for it each time
const crlFailureTTL = time.Minute

// maxCachedCRLs bounds the CRL cache; it is emptied when full
const maxCachedCRLs = 100

type cachedCRL struct {
	crl     *x509.RevocationList
	err     error
	expires time.Time
}

var crlCache = struct {
	sync.Mutex
	m map[string]cachedCRL
}{m: map[string]cachedCRL{}}

// checkChainRevocation checks every certificate of the chain but the root against the CRLs it names. A certificate
// without CRL distribution points has nothing to check.
func checkChainRevocation(ctx context.Context, chain []*x509.Certificate) error {
	for i := 0; i+1 < len(chain); i++ {
		if err := checkRevocation(ctx, chain[i], chain[i+1]); err != nil {
			return err
		}
	}
	return nil
}

func checkRevocation(ctx context.Context, cert, issuer *x509.Certificate) error {
	var lastErr error
	for _, u := range cert.CRLDistributionPoints {
		crl, err := getCRL(ctx, u, issuer)
		if err != nil {
			lastErr = err
			continue
		}
		for _, e := range crl.RevokedCertificateEntries {
			if e.SerialNumber.Cmp(cert.SerialNumber) == 0 {
				return errCertRevoked
			}
		}
		return nil
	}
	return lastErr
}

// getCRL returns the CRL at u, issued by issuer and not past its next update. Downloads go through the outbound
// host policy of webhooks (ALLOWED_HOST_LIST in [webhook], external hosts by default) and are cached.
func getCRL(ctx context.Context, u string, issuer *x509.Certificate) (*x509.RevocationList, error) {
	now := time.Now()
	crlCache.Lock()
	c, ok := crlCache.m[u]
	crlCache.Unlock()
	if !ok || now.After(c.expires) {
		c = cachedCRL{}
		c.crl, c.err = fetchCRL(ctx, u)
		c.expires = now.Add(crlFailureTTL)
		if c.err == nil {
			c.expires = now.Add(setting.X509Signatures.CRLCacheTTL)
			if !c.crl.NextUpdate.IsZero() && c.crl.NextUpdate.Before(c.expires) {
				c.expires = c.crl.NextUpdate
			}
		}
		crlCache.Lock()
		if len(crlCache.m) >= maxCachedCRLs {
			clear(crlCache.m)
		}
		crlCache.m[u] = c
		crlCache.Unlock()
	}
	if c.err != nil {
		return nil, c.err
	}
	// the URL is the certificate's, so the CRL is checked against this issuer every time
	if !bytes.Equal(c.crl.RawIssuer, issuer.RawSubject) || c.crl.CheckSignatureFrom(issuer) != nil {
		return nil, fmt.Errorf("CRL %s is not signed by the certificate's issuer", u)
	}
	if !c.crl.NextUpdate.IsZero() && now.After(c.crl.NextUpdate) {
		return nil, fmt.Errorf("CRL %s is out of date", u)
	}
	return c.crl, nil
}

func crlHostList() *hostmatcher.HostMatchList {
	v := setting.Webhook.AllowedHostList
	if v == "" {
		v = hostmatcher.MatchBuiltinExternal
	}
	return hostmatcher.ParseHostMatchList("webhook.ALLOWED_HOST_LIST", v)
}

func fetchCRL(ctx context.Context, u string) (*x509.RevocationList, error) {
	parsed, err := url.Parse(u)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("unsupported CRL location %q", u)
	}
	ctx, cancel := context.WithTimeout(ctx, setting.X509Signatures.CRLTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Transport: &http.Transport{
		DialContext:       hostmatcher.NewDialContext("x509_crl", crlHostList(), nil, nil),
		DisableKeepAlives: true,
	}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("CRL %s: status %d", u, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, setting.X509Signatures.CRLMaxSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > setting.X509Signatures.CRLMaxSize {
		return nil, fmt.Errorf("CRL %s is larger than %d bytes", u, setting.X509Signatures.CRLMaxSize)
	}
	if block, _ := pem.Decode(body); block != nil && block.Type == "X509 CRL" {
		body = block.Bytes
	}
	return x509.ParseRevocationList(body)
}
