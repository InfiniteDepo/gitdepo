// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"errors"
	"fmt"
	"time"
)

// X509Signatures holds the revocation settings of X.509 (S/MIME) commit and tag signature verification. Its own
// section name: a [repository.signing.x509] would inherit the keys of [repository.signing].
var X509Signatures = struct {
	// CRLFailOpen counts a signature as verified when no CRL of its certificate can be fetched; by default it doesn't
	CRLFailOpen bool
	// CRLTimeout bounds one CRL download
	CRLTimeout time.Duration
	// CRLCacheTTL is how long a fetched CRL is used at most (less when its next update is sooner)
	CRLCacheTTL time.Duration
	// CRLMaxSize is the largest CRL downloaded, in bytes
	CRLMaxSize int64
}{
	CRLTimeout:  10 * time.Second,
	CRLCacheTTL: time.Hour,
	CRLMaxSize:  10 << 20,
}

func loadX509SignaturesFrom(rootCfg ConfigProvider) (err error) {
	sec := rootCfg.Section("x509_signatures")
	X509Signatures.CRLFailOpen = sec.Key("CRL_FAIL_OPEN").MustBool(false)
	X509Signatures.CRLTimeout, err = sec.Key("CRL_TIMEOUT").MustDuration(10 * time.Second)
	if err == nil && X509Signatures.CRLTimeout <= 0 {
		err = errors.New("CRL_TIMEOUT must be positive")
	}
	if err == nil {
		X509Signatures.CRLCacheTTL, err = sec.Key("CRL_CACHE_TTL").MustDuration(time.Hour)
	}
	if err == nil && X509Signatures.CRLCacheTTL <= 0 {
		err = errors.New("CRL_CACHE_TTL must be positive")
	}
	if X509Signatures.CRLMaxSize = sec.Key("CRL_MAX_SIZE").MustInt64(10 << 20); err == nil && X509Signatures.CRLMaxSize <= 0 {
		err = errors.New("CRL_MAX_SIZE must be positive")
	}
	if err != nil {
		return fmt.Errorf("[x509_signatures]: %w", err)
	}
	return nil
}
