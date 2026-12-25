// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package asymkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/smallstep/pkcs7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testCA is a CA generated in the test; nothing is read from files.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	// revoked serials and the CRL served for this CA
	revoked []*big.Int
}

var testSerial atomic.Int64

func newTestCert(t *testing.T, tmpl *x509.Certificate, parent *testCA) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl.SerialNumber = big.NewInt(testSerial.Add(1) + 1000)
	parentCert, parentKey := tmpl, key
	if parent != nil {
		parentCert, parentKey = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parentCert, &key.PublicKey, parentKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert, key
}

func newTestCA(t *testing.T, name string, parent *testCA, crlURL string) *testCA {
	tmpl := &x509.Certificate{
		Subject:   pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(48 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	if crlURL != "" {
		tmpl.CRLDistributionPoints = []string{crlURL}
	}
	cert, key := newTestCert(t, tmpl, parent)
	return &testCA{cert: cert, key: key}
}

func (ca *testCA) leaf(t *testing.T, email string, notAfter time.Time, crlURL string) (*x509.Certificate, *ecdsa.PrivateKey) {
	tmpl := &x509.Certificate{
		Subject:        pkix.Name{CommonName: email},
		EmailAddresses: []string{email},
		NotBefore:      time.Now().Add(-24 * time.Hour), NotAfter: notAfter,
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection},
	}
	if crlURL != "" {
		tmpl.CRLDistributionPoints = []string{crlURL}
	}
	return newTestCert(t, tmpl, ca)
}

func (ca *testCA) crl(t *testing.T) []byte {
	var entries []x509.RevocationListEntry
	for _, s := range ca.revoked {
		entries = append(entries, x509.RevocationListEntry{SerialNumber: s, RevocationTime: time.Now()})
	}
	der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number: big.NewInt(1), ThisUpdate: time.Now().Add(-time.Hour), NextUpdate: time.Now().Add(time.Hour),
		RevokedCertificateEntries: entries,
	}, ca.cert, ca.key)
	require.NoError(t, err)
	return der
}

func x509Sign(t *testing.T, payload string, leaf *x509.Certificate, key *ecdsa.PrivateKey, chain ...*x509.Certificate) string {
	sd, err := pkcs7.NewSignedData([]byte(payload))
	require.NoError(t, err)
	require.NoError(t, sd.AddSignerChain(leaf, key, chain, pkcs7.SignerInfoConfig{}))
	sd.Detach()
	der, err := sd.Finish()
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "SIGNED MESSAGE", Bytes: der}))
}

func resetCRLCache() {
	crlCache.Lock()
	clear(crlCache.m)
	crlCache.Unlock()
}

func TestX509Verification(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := audit_model.WithSystem(db.DefaultContext, "test")
	defer test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback")()
	resetCRLCache()
	t.Cleanup(resetCRLCache)

	// root → intermediate → leaf; the intermediate and the leaf name a CRL of their issuer
	var root, inter *testCA
	crlRequests := atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		crlRequests.Add(1)
		switch r.URL.Path {
		case "/root.crl":
			_, _ = w.Write(root.crl(t))
		case "/inter.crl":
			_, _ = w.Write(inter.crl(t))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	root = newTestCA(t, "gitdepo test root", nil, "")
	inter = newTestCA(t, "gitdepo test intermediate", root, srv.URL+"/root.crl")

	_, err := AddX509TrustAnchor(ctx, 0, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.cert.Raw})))
	require.NoError(t, err)

	user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	now := time.Now()
	payload := "tree 2d491b2985a7ff848d5c02748e7ea9f9f7619f9f\nauthor user2 <user2@example.com> 1 +0000\ncommitter user2 <user2@example.com> 1 +0000\n\nsigned\n"
	verify := func(sig, email string, when time.Time) *ObjectVerification {
		o := GitObject{
			ID:        git.Sha1ObjectFormat.EmptyObjectID(),
			Committer: &git.Signature{Name: "user2", Email: email, When: when},
			Signature: &git.ObjectSignature{Signature: sig, Payload: payload},
		}
		return ParseObjectWithSignature(ctx, &o)
	}

	leaf, key := inter.leaf(t, "user2@example.com", now.Add(24*time.Hour), srv.URL+"/inter.crl")
	good := x509Sign(t, payload, leaf, key, inter.cert)

	t.Run("Verified", func(t *testing.T) {
		v := verify(good, "user2@example.com", now)
		assert.True(t, v.Verified, v.Reason)
		assert.Equal(t, user2.ID, v.SigningUser.ID)
		require.NotNil(t, v.SigningX509)
		assert.Equal(t, "CN=user2@example.com", v.SigningX509.Subject)
		assert.Equal(t, "CN=gitdepo test intermediate", v.SigningX509.Issuer)
		assert.Equal(t, strings.ToUpper(leaf.SerialNumber.Text(16)), v.SigningX509.Serial)
		assert.Contains(t, v.Reason, "X.509")
		// the committer trust model trusts it
		require.NoError(t, CalculateTrustStatus(v, 3, nil, nil)) // repo_model.CommitterTrustModel
		assert.Equal(t, "trusted", v.TrustStatus)
	})

	t.Run("CRLs are cached", func(t *testing.T) {
		before := crlRequests.Load()
		assert.True(t, verify(good, "user2@example.com", now).Verified)
		assert.Equal(t, before, crlRequests.Load())
	})

	t.Run("Changed payload", func(t *testing.T) {
		o := GitObject{
			ID:        git.Sha1ObjectFormat.EmptyObjectID(),
			Committer: &git.Signature{Name: "user2", Email: "user2@example.com", When: now},
			Signature: &git.ObjectSignature{Signature: good, Payload: payload + "x"},
		}
		v := ParseObjectWithSignature(ctx, &o)
		assert.False(t, v.Verified)
		assert.True(t, v.Warning)
		assert.Equal(t, x509BadSignature, v.Reason)
	})

	t.Run("Untrusted CA", func(t *testing.T) {
		other := newTestCA(t, "someone else", nil, "")
		l, k := other.leaf(t, "user2@example.com", now.Add(time.Hour), "")
		v := verify(x509Sign(t, payload, l, k), "user2@example.com", now)
		assert.False(t, v.Verified)
		assert.Equal(t, x509Untrusted, v.Reason)
		assert.NotNil(t, v.SigningX509)
	})

	t.Run("Intermediate missing", func(t *testing.T) {
		v := verify(x509Sign(t, payload, leaf, key), "user2@example.com", now)
		assert.False(t, v.Verified)
		assert.Equal(t, x509Untrusted, v.Reason)
	})

	t.Run("Expired at commit time", func(t *testing.T) {
		v := verify(good, "user2@example.com", now.Add(36*time.Hour))
		assert.False(t, v.Verified)
		assert.Equal(t, x509Expired, v.Reason)
	})

	t.Run("Email mismatch", func(t *testing.T) {
		l, k := inter.leaf(t, "someone@example.com", now.Add(time.Hour), "")
		v := verify(x509Sign(t, payload, l, k, inter.cert), "user2@example.com", now)
		assert.False(t, v.Verified)
		assert.Equal(t, x509EmailMismatch, v.Reason)
	})

	t.Run("Email not activated", func(t *testing.T) {
		// user2-2@example.com belongs to user2 but isn't activated
		l, k := inter.leaf(t, "user2-2@example.com", now.Add(time.Hour), "")
		v := verify(x509Sign(t, payload, l, k, inter.cert), "user2-2@example.com", now)
		assert.False(t, v.Verified)
		assert.Equal(t, x509EmailMismatch, v.Reason)
	})

	t.Run("Unknown committer", func(t *testing.T) {
		l, k := inter.leaf(t, "nobody@example.com", now.Add(time.Hour), "")
		v := verify(x509Sign(t, payload, l, k, inter.cert), "nobody@example.com", now)
		assert.False(t, v.Verified)
		assert.Equal(t, x509EmailMismatch, v.Reason)
	})

	t.Run("Revoked", func(t *testing.T) {
		l, k := inter.leaf(t, "user2@example.com", now.Add(time.Hour), srv.URL+"/inter.crl")
		inter.revoked = append(inter.revoked, l.SerialNumber)
		resetCRLCache()
		v := verify(x509Sign(t, payload, l, k, inter.cert), "user2@example.com", now)
		assert.False(t, v.Verified)
		assert.True(t, v.Warning)
		assert.Equal(t, x509Revoked, v.Reason)
	})

	t.Run("Revoked intermediate", func(t *testing.T) {
		root.revoked = append(root.revoked, inter.cert.SerialNumber)
		defer func() { root.revoked = nil }()
		resetCRLCache()
		v := verify(good, "user2@example.com", now)
		assert.Equal(t, x509Revoked, v.Reason)
		resetCRLCache()
	})

	t.Run("CRL unreachable", func(t *testing.T) {
		l, k := inter.leaf(t, "user2@example.com", now.Add(time.Hour), srv.URL+"/missing.crl")
		sig := x509Sign(t, payload, l, k, inter.cert)
		v := verify(sig, "user2@example.com", now)
		assert.False(t, v.Verified)
		assert.Equal(t, x509RevocationUnknown, v.Reason)

		defer test.MockVariableValue(&setting.X509Signatures.CRLFailOpen, true)()
		assert.True(t, verify(sig, "user2@example.com", now).Verified)
	})

	t.Run("CRL host refused by the outbound policy", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Webhook.AllowedHostList, "")() // external hosts only
		resetCRLCache()
		defer resetCRLCache()
		v := verify(good, "user2@example.com", now)
		assert.False(t, v.Verified)
		assert.Equal(t, x509RevocationUnknown, v.Reason)
	})

	t.Run("CRL signed by another CA", func(t *testing.T) {
		other := newTestCA(t, "gitdepo test intermediate", nil, "") // same name, other key
		mux := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(other.crl(t)) }))
		defer mux.Close()
		l, k := inter.leaf(t, "user2@example.com", now.Add(time.Hour), mux.URL+"/inter.crl")
		v := verify(x509Sign(t, payload, l, k, inter.cert), "user2@example.com", now)
		assert.Equal(t, x509RevocationUnknown, v.Reason)
	})

	t.Run("Tag", func(t *testing.T) {
		tagPayload := "object 2d491b2985a7ff848d5c02748e7ea9f9f7619f9f\ntype commit\ntag v1\ntagger user2 <user2@example.com> 1 +0000\n\nrelease\n"
		o := GitObject{
			ID:        git.Sha1ObjectFormat.EmptyObjectID(),
			Committer: &git.Signature{Name: "user2", Email: "user2@example.com", When: now},
			Signature: &git.ObjectSignature{Signature: x509Sign(t, tagPayload, leaf, key, inter.cert), Payload: tagPayload},
		}
		v := ParseObjectWithSignature(ctx, &o)
		assert.True(t, v.Verified, v.Reason)
		assert.NotNil(t, v.SigningX509)
	})

	t.Run("Garbage", func(t *testing.T) {
		v := verify("-----BEGIN SIGNED MESSAGE-----\nAAAA\n-----END SIGNED MESSAGE-----\n", "user2@example.com", now)
		assert.False(t, v.Verified)
		assert.Equal(t, "gpg.error.extract_sign", v.Reason)
	})

	t.Run("No trust anchors", func(t *testing.T) {
		anchors, err := FindX509TrustAnchors(ctx, 0)
		require.NoError(t, err)
		require.Len(t, anchors, 1)
		require.NoError(t, DeleteX509TrustAnchor(ctx, 0, anchors[0].ID))
		v := verify(good, "user2@example.com", now)
		assert.False(t, v.Verified)
		assert.Equal(t, x509Untrusted, v.Reason)
	})
}

func TestX509TrustAnchor(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := audit_model.WithSystem(db.DefaultContext, "test")
	ca := newTestCA(t, "anchor test", nil, "")
	pemCA := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}))

	a, err := AddX509TrustAnchor(ctx, 0, pemCA)
	require.NoError(t, err)
	assert.Equal(t, "CN=anchor test", a.Subject)
	assert.Len(t, a.Fingerprint, 64)
	assert.Equal(t, ca.cert.NotAfter.Unix(), a.NotAfter().Unix())

	_, err = AddX509TrustAnchor(ctx, 0, pemCA)
	require.ErrorContains(t, err, "already trusted")

	leaf, _ := ca.leaf(t, "x@example.com", time.Now().Add(time.Hour), "")
	_, err = AddX509TrustAnchor(ctx, 0, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw})))
	require.ErrorContains(t, err, "not a CA certificate")
	_, err = AddX509TrustAnchor(ctx, 0, "nonsense")
	require.ErrorContains(t, err, "not a PEM certificate")
	_, err = AddX509TrustAnchor(ctx, 0, pemCA+pemCA)
	require.ErrorContains(t, err, "one certificate at a time")

	require.ErrorContains(t, DeleteX509TrustAnchor(ctx, 5, a.ID), "does not exist") // not the site's
	require.NoError(t, DeleteX509TrustAnchor(ctx, 0, a.ID))

	for _, action := range []string{"admin.x509_trust_anchor.added", "admin.x509_trust_anchor.deleted"} {
		e := new(audit_model.Entry)
		has, err := db.GetEngine(ctx).Where("action = ? AND target_id = ?", action, a.ID).Get(e)
		require.NoError(t, err)
		assert.True(t, has, action)
		assert.Contains(t, e.Data, a.Fingerprint, action)
	}
}
