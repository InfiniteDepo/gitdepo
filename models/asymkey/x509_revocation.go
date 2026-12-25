// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package asymkey

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"forgejo.org/modules/hostmatcher"
	"forgejo.org/modules/setting"

	"golang.org/x/sync/singleflight"
)

var (
	errCertRevoked = errors.New("certificate revoked")
	// errExpiredNotOnCRL: the certificate has expired by now and its CRL doesn't promise to keep listing expired
	// certificates, so a revocation may have been dropped from it
	errExpiredNotOnCRL = errors.New("certificate expired and no longer covered by its CRL")
)

const (
	// crlFailureTTL is how long a failed CRL download is remembered, so a page of commits doesn't wait for it each time
	crlFailureTTL = time.Minute
	// maxCachedCRLs bounds the CRL cache
	maxCachedCRLs = 100
	// maxCRLDistributionPoints is how many distribution points of one certificate are tried
	maxCRLDistributionPoints = 3
	// crlClockSkew is how far in the future a CRL's this-update time may be
	crlClockSkew = 5 * time.Minute
)

// weakCRLSignatures are refused; CheckSignatureFrom accepts SHA-1 on CRLs
var weakCRLSignatures = []x509.SignatureAlgorithm{x509.MD5WithRSA, x509.SHA1WithRSA, x509.ECDSAWithSHA1, x509.DSAWithSHA1}

// oidExpiredCertsOnCRL is the CRL extension ExpiredCertsOnCRL (X.509, 2.5.29.60): certificates that expire on or
// after its date stay on the CRL
var oidExpiredCertsOnCRL = asn1.ObjectIdentifier{2, 5, 29, 60}

type cachedCRL struct {
	crl     *x509.RevocationList
	err     error
	expires time.Time
}

var (
	crlCache = struct {
		sync.Mutex
		m map[string]cachedCRL
	}{m: map[string]cachedCRL{}}
	crlFetches singleflight.Group
)

// checkChainRevocation checks every certificate of the chain but the anchor against the CRLs it names, within one
// time budget. A certificate without CRL distribution points has nothing to check. One that has expired by now is
// refused unless its CRL keeps expired certificates (ExpiredCertsOnCRL): CAs drop expired serials from their CRLs, so
// a backdated commit could otherwise pass with a revoked certificate.
func checkChainRevocation(ctx context.Context, chain []*x509.Certificate) error {
	ctx, cancel := context.WithTimeout(ctx, setting.X509Signatures.CRLTimeout)
	defer cancel()
	for i := 0; i+1 < len(chain); i++ {
		if err := checkRevocation(ctx, chain[i], chain[i+1]); err != nil {
			return err
		}
	}
	return nil
}

func checkRevocation(ctx context.Context, cert, issuer *x509.Certificate) error {
	expired := time.Now().After(cert.NotAfter)
	var lastErr error
	for i, u := range cert.CRLDistributionPoints {
		if i == maxCRLDistributionPoints {
			break
		}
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
		if expired && !keepsExpired(crl, cert) {
			lastErr = errExpiredNotOnCRL // another distribution point may keep expired certificates
			continue
		}
		return nil
	}
	if expired && lastErr != nil {
		return errExpiredNotOnCRL // also with CRL_FAIL_OPEN: only the CRL could vouch for it
	}
	return lastErr
}

// keepsExpired: the CRL carries ExpiredCertsOnCRL with a date no later than the certificate's expiry.
func keepsExpired(crl *x509.RevocationList, cert *x509.Certificate) bool {
	for _, ext := range crl.Extensions {
		if !ext.Id.Equal(oidExpiredCertsOnCRL) {
			continue
		}
		var since time.Time
		if rest, err := asn1.UnmarshalWithParams(ext.Value, &since, "generalized"); err != nil || len(rest) != 0 {
			return false
		}
		return !cert.NotAfter.Before(since)
	}
	return false
}

// getCRL returns the CRL at u, issued by issuer and current. Downloads go through the outbound host policy of
// webhooks (ALLOWED_HOST_LIST in [webhook], external hosts by default), are cached, and are shared by concurrent
// callers.
func getCRL(ctx context.Context, u string, issuer *x509.Certificate) (*x509.RevocationList, error) {
	now := time.Now()
	crlCache.Lock()
	c, ok := crlCache.m[u]
	crlCache.Unlock()
	if !ok || now.After(c.expires) {
		if err := ctx.Err(); err != nil { // the budget is used up: start no more downloads
			return nil, fmt.Errorf("CRL %s: %w", u, err)
		}
		timeout := setting.X509Signatures.CRLTimeout
		ch := crlFetches.DoChan(u, func() (any, error) {
			// detached from the caller, so a caller that gives up doesn't fail the others
			fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
			defer cancel()
			return fetchAndCacheCRL(fetchCtx, u), nil
		})
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("CRL %s: %w", u, ctx.Err())
		case r := <-ch:
			c = r.Val.(cachedCRL)
		}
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

func fetchAndCacheCRL(ctx context.Context, u string) cachedCRL {
	now := time.Now()
	c := cachedCRL{expires: now.Add(crlFailureTTL)}
	c.crl, c.err = fetchCRL(ctx, u)
	switch {
	case c.err != nil:
	case slices.Contains(weakCRLSignatures, c.crl.SignatureAlgorithm):
		c.crl, c.err = nil, fmt.Errorf("CRL %s is signed with %s", u, c.crl.SignatureAlgorithm)
	case !c.crl.NextUpdate.IsZero() && !now.Before(c.crl.NextUpdate):
		c.crl, c.err = nil, fmt.Errorf("CRL %s is out of date", u) // remembered as a failure, not fetched again at once
	case c.crl.ThisUpdate.After(now.Add(crlClockSkew)):
		c.crl, c.err = nil, fmt.Errorf("CRL %s is not valid yet", u)
	default:
		c.expires = now.Add(setting.X509Signatures.CRLCacheTTL)
		if !c.crl.NextUpdate.IsZero() && c.crl.NextUpdate.Before(c.expires) {
			c.expires = c.crl.NextUpdate
		}
	}

	crlCache.Lock()
	defer crlCache.Unlock()
	if _, ok := crlCache.m[u]; !ok && len(crlCache.m) >= maxCachedCRLs {
		// drop what has expired, else the entry that expires first
		first := ""
		for k, v := range crlCache.m {
			if now.After(v.expires) {
				delete(crlCache.m, k)
			} else if first == "" || v.expires.Before(crlCache.m[first].expires) {
				first = k
			}
		}
		if len(crlCache.m) >= maxCachedCRLs {
			delete(crlCache.m, first)
		}
	}
	crlCache.m[u] = c
	return c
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	// every connection, redirects included, is checked by the host policy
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
