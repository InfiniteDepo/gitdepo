// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package asymkey

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
)

// maxTrustAnchorPEM bounds an uploaded CA certificate
const maxTrustAnchorPEM = 64 << 10

// X509TrustAnchor is a CA certificate (root or intermediate) that X.509 commit and tag signatures may chain to.
// OwnerID 0 is the site's trust store; an organization's own store is a follow-up.
type X509TrustAnchor struct {
	ID          int64              `xorm:"pk autoincr"`
	OwnerID     int64              `xorm:"UNIQUE(s) NOT NULL DEFAULT 0"`
	Fingerprint string             `xorm:"UNIQUE(s) VARCHAR(64) NOT NULL"` // SHA-256 of the DER, lower-case hex
	Subject     string             `xorm:"TEXT"`
	Content     string             `xorm:"TEXT NOT NULL"` // PEM
	CreatedUnix timeutil.TimeStamp `xorm:"created"`

	cert *x509.Certificate `xorm:"-"`
}

func init() {
	db.RegisterModel(new(X509TrustAnchor))
}

// Certificate returns the parsed certificate, or nil if the stored PEM no longer parses.
func (a *X509TrustAnchor) Certificate() *x509.Certificate {
	if a.cert == nil {
		a.cert, _ = parseTrustAnchorPEM(a.Content)
	}
	return a.cert
}

// NotAfter is the end of the certificate's validity, zero if it doesn't parse.
func (a *X509TrustAnchor) NotAfter() time.Time {
	if c := a.Certificate(); c != nil {
		return c.NotAfter
	}
	return time.Time{}
}

// parseTrustAnchorPEM accepts exactly one PEM CERTIFICATE block holding a CA certificate.
func parseTrustAnchorPEM(content string) (*x509.Certificate, error) {
	if len(content) > maxTrustAnchorPEM {
		return nil, util.NewInvalidArgumentErrorf("the certificate is too large")
	}
	block, rest := pem.Decode([]byte(content))
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, util.NewInvalidArgumentErrorf("not a PEM certificate")
	}
	if next, _ := pem.Decode(rest); next != nil {
		return nil, util.NewInvalidArgumentErrorf("add one certificate at a time")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, util.NewInvalidArgumentErrorf("the certificate doesn't parse")
	}
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return nil, util.NewInvalidArgumentErrorf("not a CA certificate")
	}
	return cert, nil
}

func certFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// FindX509TrustAnchors lists the trust anchors of the owner (0 = the site), oldest first.
func FindX509TrustAnchors(ctx context.Context, ownerID int64) ([]*X509TrustAnchor, error) {
	anchors := make([]*X509TrustAnchor, 0, 4)
	return anchors, db.GetEngine(ctx).Where("owner_id = ?", ownerID).OrderBy("id").Find(&anchors)
}

// x509TrustAnchorPool is the site's trust store as a pool, read once per request.
func x509TrustAnchorPool(ctx context.Context) (*x509.CertPool, error) {
	return cache.GetWithContextCache(ctx, "x509_trust_anchors", int64(0), func() (*x509.CertPool, error) {
		anchors, err := FindX509TrustAnchors(ctx, 0)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		for _, a := range anchors {
			if cert := a.Certificate(); cert != nil {
				pool.AddCert(cert)
			}
		}
		return pool, nil
	})
}

// AddX509TrustAnchor stores a CA certificate in the owner's trust store (0 = the site) and records it.
func AddX509TrustAnchor(ctx context.Context, ownerID int64, content string) (*X509TrustAnchor, error) {
	cert, err := parseTrustAnchorPEM(content)
	if err != nil {
		return nil, err
	}
	a := &X509TrustAnchor{
		OwnerID:     ownerID,
		Fingerprint: certFingerprint(cert),
		Subject:     cert.Subject.String(),
		Content:     string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})),
	}
	err = db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.Insert(ctx, a); err != nil {
			return err
		}
		return recordTrustAnchor(ctx, "admin.x509_trust_anchor.added", a, cert)
	})
	if err != nil {
		// the unique key decides between concurrent adds; read after the rollback
		if has, _ := db.GetEngine(ctx).Where("owner_id = ? AND fingerprint = ?", ownerID, a.Fingerprint).Exist(new(X509TrustAnchor)); has {
			return nil, util.NewAlreadyExistErrorf("the certificate is already trusted")
		}
		return nil, err
	}
	cache.RemoveContextData(ctx, "x509_trust_anchors", int64(0))
	return a, nil
}

// DeleteX509TrustAnchor removes a trust anchor of the owner (0 = the site) and records it.
func DeleteX509TrustAnchor(ctx context.Context, ownerID, id int64) error {
	defer cache.RemoveContextData(ctx, "x509_trust_anchors", int64(0))
	return db.WithTx(ctx, func(ctx context.Context) error {
		a := new(X509TrustAnchor)
		has, err := db.GetEngine(ctx).Where("id = ? AND owner_id = ?", id, ownerID).Get(a)
		if err != nil {
			return err
		}
		if !has {
			return util.NewNotExistErrorf("trust anchor %d does not exist", id)
		}
		if _, err := db.GetEngine(ctx).ID(a.ID).Delete(new(X509TrustAnchor)); err != nil {
			return err
		}
		return recordTrustAnchor(ctx, "admin.x509_trust_anchor.deleted", a, a.Certificate())
	})
}

func recordTrustAnchor(ctx context.Context, action string, a *X509TrustAnchor, cert *x509.Certificate) error {
	data := map[string]any{"subject": a.Subject, "fingerprint": a.Fingerprint}
	if cert != nil {
		data["serial"] = cert.SerialNumber.Text(16)
		data["expires"] = cert.NotAfter.Unix()
	}
	return audit_model.Record(ctx, audit_model.Event{
		Action: action, Result: audit_model.ResultSuccess, OwnerID: a.OwnerID,
		TargetType: "x509_trust_anchor", TargetID: a.ID, TargetName: a.Subject, Data: data,
	})
}
