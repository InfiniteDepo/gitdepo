// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package asymkey

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	user_model "forgejo.org/models/user"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"

	"github.com/smallstep/pkcs7"
)

// x509SignatureBegin starts an S/MIME signature, as gpgsm and smimesign write it
const x509SignatureBegin = "-----BEGIN SIGNED MESSAGE-----"

// llu:TrKeys
const (
	x509BadSignature      = "x509.error.bad_signature"
	x509Untrusted         = "x509.error.untrusted"
	x509Expired           = "x509.error.expired"
	x509EmailMismatch     = "x509.error.email_mismatch"
	x509Revoked           = "x509.error.revoked"
	x509RevocationUnknown = "x509.error.revocation_unknown"
)

// X509Signer describes the certificate of a verified (or suspicious) X.509 signature.
type X509Signer struct {
	Subject     string
	Issuer      string
	Serial      string // upper-case hex
	Fingerprint string // SHA-256 of the DER, lower-case hex
}

// ParseObjectWithX509Signature verifies an S/MIME (PKCS#7 detached) signature: it must be valid for the payload,
// its certificate must chain to a trusted CA certificate and be valid at the commit (or tag) time, carry the
// committer's email, which must be an activated email of the committer's account, and not be revoked.
func ParseObjectWithX509Signature(ctx context.Context, c *GitObject, committer *user_model.User) *ObjectVerification {
	fail := func(reason string, signer *x509.Certificate) *ObjectVerification {
		v := &ObjectVerification{CommittingUser: committer, Reason: reason}
		if signer != nil {
			v.SigningX509 = describeX509Signer(signer)
			v.Warning = reason == x509BadSignature || reason == x509Revoked
		}
		return v
	}

	block, _ := pem.Decode([]byte(c.Signature.Signature))
	if block == nil || block.Type != "SIGNED MESSAGE" {
		return fail("gpg.error.extract_sign", nil)
	}
	p7, err := pkcs7.Parse(block.Bytes)
	if err != nil {
		return fail("gpg.error.extract_sign", nil)
	}
	signer := p7.GetOnlySigner()
	if signer == nil || len(p7.Content) != 0 { // one signer, detached
		return fail("gpg.error.extract_sign", nil)
	}
	p7.Content = []byte(c.Signature.Payload)
	if err := p7.Verify(); err != nil { // the signature only: the chain is checked below at the commit time
		return fail(x509BadSignature, signer)
	}

	anchors, err := FindX509TrustAnchors(ctx, 0)
	if err != nil {
		log.Error("FindX509TrustAnchors: %v", err)
		return fail(x509Untrusted, signer)
	}
	roots := x509.NewCertPool()
	for _, a := range anchors {
		if cert := a.Certificate(); cert != nil {
			roots.AddCert(cert)
		}
	}
	intermediates := x509.NewCertPool()
	for _, cert := range p7.Certificates {
		intermediates.AddCert(cert)
	}
	chains, err := signer.Verify(x509.VerifyOptions{
		Roots:         roots,
		Intermediates: intermediates,
		CurrentTime:   c.Committer.When,
		KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection, x509.ExtKeyUsageCodeSigning},
	})
	if err != nil {
		var invalid x509.CertificateInvalidError
		if errors.As(err, &invalid) && invalid.Reason == x509.Expired {
			return fail(x509Expired, signer)
		}
		return fail(x509Untrusted, signer)
	}

	if committer.ID == 0 || !x509EmailMatches(ctx, signer, committer, c.Committer.Email) {
		return fail(x509EmailMismatch, signer)
	}

	if err := checkChainRevocation(ctx, chains[0]); err != nil {
		if errors.Is(err, errCertRevoked) {
			return fail(x509Revoked, signer)
		}
		if !setting.X509Signatures.CRLFailOpen {
			log.Warn("X.509 signature of %s: revocation unknown: %v", c.ID, err)
			return fail(x509RevocationUnknown, signer)
		}
	}

	s := describeX509Signer(signer)
	return &ObjectVerification{
		CommittingUser: committer,
		Verified:       true,
		Reason:         fmt.Sprintf("%s / X.509 %s", committer.Name, s.Serial),
		SigningUser:    committer,
		SigningEmail:   c.Committer.Email,
		SigningX509:    s,
	}
}

// x509EmailMatches: the certificate names the committer email, which is an activated email of the committer.
func x509EmailMatches(ctx context.Context, cert *x509.Certificate, committer *user_model.User, email string) bool {
	inCert := false
	for _, e := range cert.EmailAddresses {
		if strings.EqualFold(e, email) {
			inCert = true
			break
		}
	}
	if !inCert {
		return false
	}
	emails, err := user_model.GetEmailAddresses(ctx, committer.ID)
	if err != nil {
		log.Error("GetEmailAddresses: %v", err)
		return false
	}
	for _, e := range emails {
		if e.IsActivated && strings.EqualFold(e.Email, email) {
			return true
		}
	}
	return false
}

func describeX509Signer(cert *x509.Certificate) *X509Signer {
	return &X509Signer{
		Subject:     cert.Subject.String(),
		Issuer:      cert.Issuer.String(),
		Serial:      strings.ToUpper(cert.SerialNumber.Text(16)),
		Fingerprint: certFingerprint(cert),
	}
}
