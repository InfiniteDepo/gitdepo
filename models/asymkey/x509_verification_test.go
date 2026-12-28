// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package asymkey

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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

func (ca *testCA) leaf(t *testing.T, email string, notAfter time.Time, crlURL string, opts ...func(*x509.Certificate)) (*x509.Certificate, *ecdsa.PrivateKey) {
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
	for _, opt := range opts {
		opt(tmpl)
	}
	return newTestCert(t, tmpl, ca)
}

func (ca *testCA) crl(t *testing.T, opts ...func(*x509.RevocationList)) []byte {
	var entries []x509.RevocationListEntry
	for _, s := range ca.revoked {
		entries = append(entries, x509.RevocationListEntry{SerialNumber: s, RevocationTime: time.Now()})
	}
	tmpl := &x509.RevocationList{
		Number: big.NewInt(1), ThisUpdate: time.Now().Add(-time.Hour), NextUpdate: time.Now().Add(time.Hour),
		RevokedCertificateEntries: entries,
	}
	for _, opt := range opts {
		opt(tmpl)
	}
	der, err := x509.CreateRevocationList(rand.Reader, tmpl, ca.cert, ca.key)
	require.NoError(t, err)
	return der
}

func x509Sign(t *testing.T, payload string, leaf *x509.Certificate, key *ecdsa.PrivateKey, chain ...*x509.Certificate) string {
	return x509SignWith(t, nil, payload, leaf, key, chain...)
}

func x509SignWith(t *testing.T, digest asn1.ObjectIdentifier, payload string, leaf *x509.Certificate, key *ecdsa.PrivateKey, chain ...*x509.Certificate) string {
	sd, err := pkcs7.NewSignedData([]byte(payload))
	require.NoError(t, err)
	if digest == nil {
		digest = pkcs7.OIDDigestAlgorithmSHA256 // pkcs7 defaults to SHA-1, which is refused
	}
	sd.SetDigestAlgorithm(digest)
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
		require.NotNil(t, v.SigningX509)
		// what the signer wrote isn't shown for an untrusted certificate
		assert.Empty(t, v.SigningX509.Subject)
		assert.Empty(t, v.SigningX509.Issuer)
		assert.Equal(t, strings.ToUpper(l.SerialNumber.Text(16)), v.SigningX509.Serial)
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

	t.Run("Signing time outside the certificate's validity", func(t *testing.T) {
		l, k := inter.leaf(t, "user2@example.com", now.Add(48*time.Hour), "", func(c *x509.Certificate) {
			c.NotBefore = now.Add(time.Hour) // the signature's signingTime is now
		})
		v := verify(x509Sign(t, payload, l, k, inter.cert), "user2@example.com", now.Add(2*time.Hour))
		assert.False(t, v.Verified)
		assert.False(t, v.Warning)
		assert.Equal(t, x509Expired, v.Reason)
	})

	t.Run("Encryption-only certificate", func(t *testing.T) {
		l, k := inter.leaf(t, "user2@example.com", now.Add(time.Hour), "", func(c *x509.Certificate) {
			c.KeyUsage = x509.KeyUsageKeyEncipherment
		})
		v := verify(x509Sign(t, payload, l, k, inter.cert), "user2@example.com", now)
		assert.False(t, v.Verified)
		assert.Equal(t, x509NotForSigning, v.Reason)
	})

	t.Run("Content commitment is enough", func(t *testing.T) {
		l, k := inter.leaf(t, "user2@example.com", now.Add(time.Hour), "", func(c *x509.Certificate) {
			c.KeyUsage = x509.KeyUsageContentCommitment
		})
		assert.True(t, verify(x509Sign(t, payload, l, k, inter.cert), "user2@example.com", now).Verified)
	})

	t.Run("Server certificate", func(t *testing.T) {
		l, k := inter.leaf(t, "user2@example.com", now.Add(time.Hour), "", func(c *x509.Certificate) {
			c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		})
		v := verify(x509Sign(t, payload, l, k, inter.cert), "user2@example.com", now)
		assert.False(t, v.Verified)
		assert.Equal(t, x509Untrusted, v.Reason)
	})

	t.Run("SHA-1 digest", func(t *testing.T) {
		v := verify(x509SignWith(t, pkcs7.OIDDigestAlgorithmSHA1, payload, leaf, key, inter.cert), "user2@example.com", now)
		assert.False(t, v.Verified)
		assert.False(t, v.Warning)
		assert.Equal(t, x509WeakAlgorithm, v.Reason)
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

func TestX509Revocation(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := audit_model.WithSystem(db.DefaultContext, "test")
	defer test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback")()
	resetCRLCache()
	t.Cleanup(resetCRLCache)

	var (
		ca       *testCA
		mu       sync.Mutex
		crlOpts  []func(*x509.RevocationList)
		requests = map[string]int{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests[r.URL.Path]++
		opts := crlOpts
		mu.Unlock()
		switch {
		case r.URL.Path == "/ca.crl":
			_, _ = w.Write(ca.crl(t, opts...))
		case r.URL.Path == "/plain.crl":
			_, _ = w.Write(ca.crl(t))
		case r.URL.Path == "/redirect.crl":
			http.Redirect(w, r, "http://10.0.0.1/ca.crl", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/slow"):
			<-r.Context().Done() // until the client gives up
		case r.URL.Path == "/shared.crl":
			time.Sleep(200 * time.Millisecond)
			_, _ = w.Write(ca.crl(t))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	count := func(path string) int {
		mu.Lock()
		defer mu.Unlock()
		return requests[path]
	}
	setCRL := func(opts ...func(*x509.RevocationList)) {
		mu.Lock()
		crlOpts = opts
		mu.Unlock()
		resetCRLCache()
	}

	ca = newTestCA(t, "gitdepo revocation test CA", nil, "")
	_, err := AddX509TrustAnchor(ctx, 0, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw})))
	require.NoError(t, err)
	now := time.Now()
	payload := "tree 2d491b2985a7ff848d5c02748e7ea9f9f7619f9f\nauthor user2 <user2@example.com> 1 +0000\ncommitter user2 <user2@example.com> 1 +0000\n\nsigned\n"
	verify := func(sig string, when time.Time) *ObjectVerification {
		o := GitObject{
			ID:        git.Sha1ObjectFormat.EmptyObjectID(),
			Committer: &git.Signature{Name: "user2", Email: "user2@example.com", When: when},
			Signature: &git.ObjectSignature{Signature: sig, Payload: payload},
		}
		return ParseObjectWithSignature(ctx, &o)
	}
	leafAt := func(crlURLs ...string) string {
		l, k := ca.leaf(t, "user2@example.com", now.Add(time.Hour), "", func(c *x509.Certificate) { c.CRLDistributionPoints = crlURLs })
		return x509Sign(t, payload, l, k)
	}
	expiredCertsOnCRL := func(since time.Time) func(*x509.RevocationList) {
		value, err := asn1.MarshalWithParams(since.UTC().Truncate(time.Second), "generalized")
		require.NoError(t, err)
		return func(l *x509.RevocationList) {
			l.ExtraExtensions = append(l.ExtraExtensions, pkix.Extension{Id: oidExpiredCertsOnCRL, Value: value})
		}
	}

	t.Run("Revoked certificate that has expired, backdated commit", func(t *testing.T) {
		// expired an hour ago; the CA has dropped its serial from the CRL since. Signed without signed attributes,
		// so there is no signingTime (which the signer could backdate as well).
		l, k := ca.leaf(t, "user2@example.com", now.Add(-time.Hour), srv.URL+"/ca.crl")
		signNoAttr := func(l *x509.Certificate, k *ecdsa.PrivateKey) string { return signNoAttrFor(t, payload, l, k) }
		sig := signNoAttr(l, k)
		backdated := now.Add(-2 * time.Hour)
		setCRL()
		v := verify(sig, backdated)
		assert.False(t, v.Verified)
		assert.Equal(t, x509ExpiredUnchecked, v.Reason)

		defer test.MockVariableValue(&setting.X509Signatures.CRLFailOpen, true)()
		assert.Equal(t, x509ExpiredUnchecked, verify(sig, backdated).Reason)

		// a CRL that keeps expired certificates decides
		setCRL(expiredCertsOnCRL(l.NotAfter.Add(-24 * time.Hour)))
		assert.True(t, verify(sig, backdated).Verified)
		ca.revoked = []*big.Int{l.SerialNumber}
		defer func() { ca.revoked = nil }()
		setCRL(expiredCertsOnCRL(l.NotAfter.Add(-24 * time.Hour)))
		assert.Equal(t, x509Revoked, verify(sig, backdated).Reason)
		// only for certificates expired on or after its date
		ca.revoked = nil
		setCRL(expiredCertsOnCRL(l.NotAfter.Add(24 * time.Hour)))
		assert.Equal(t, x509ExpiredUnchecked, verify(sig, backdated).Reason)

		// and without any reachable CRL, also fail-open refuses it
		l, k = ca.leaf(t, "user2@example.com", now.Add(-time.Hour), srv.URL+"/missing.crl")
		assert.Equal(t, x509ExpiredUnchecked, verify(signNoAttr(l, k), backdated).Reason)
	})

	t.Run("Stale CRL is remembered as a failure", func(t *testing.T) {
		setCRL(func(l *x509.RevocationList) {
			l.ThisUpdate, l.NextUpdate = now.Add(-2*time.Hour), now.Add(-time.Minute)
		})
		sig := leafAt(srv.URL + "/ca.crl")
		before := count("/ca.crl")
		assert.Equal(t, x509RevocationUnknown, verify(sig, now).Reason)
		assert.Equal(t, x509RevocationUnknown, verify(sig, now).Reason)
		assert.Equal(t, before+1, count("/ca.crl"))
	})

	t.Run("SHA-1 signed CRL", func(t *testing.T) {
		setCRL(func(l *x509.RevocationList) { l.SignatureAlgorithm = x509.ECDSAWithSHA1 })
		assert.Equal(t, x509RevocationUnknown, verify(leafAt(srv.URL+"/ca.crl"), now).Reason)
		setCRL()
		assert.True(t, verify(leafAt(srv.URL+"/ca.crl"), now).Verified)
	})

	t.Run("Next distribution point keeps expired certificates", func(t *testing.T) {
		// the first CRL doesn't keep expired certificates, the second does
		setCRL(expiredCertsOnCRL(now.Add(-48 * time.Hour)))
		l, k := ca.leaf(t, "user2@example.com", now.Add(-time.Hour), "", func(c *x509.Certificate) {
			c.CRLDistributionPoints = []string{srv.URL + "/plain.crl", srv.URL + "/ca.crl"}
		})
		sig := signNoAttrFor(t, payload, l, k)
		assert.True(t, verify(sig, now.Add(-2*time.Hour)).Verified)
		assert.Equal(t, 1, count("/plain.crl"))
	})

	t.Run("CRL from the future", func(t *testing.T) {
		setCRL(func(l *x509.RevocationList) {
			l.ThisUpdate, l.NextUpdate = now.Add(time.Hour), now.Add(2*time.Hour)
		})
		assert.Equal(t, x509RevocationUnknown, verify(leafAt(srv.URL+"/ca.crl"), now).Reason)
	})

	t.Run("CRL over the size limit", func(t *testing.T) {
		setCRL()
		defer test.MockVariableValue(&setting.X509Signatures.CRLMaxSize, 64)()
		assert.Equal(t, x509RevocationUnknown, verify(leafAt(srv.URL+"/ca.crl"), now).Reason)
	})

	t.Run("Redirect to a host the policy refuses", func(t *testing.T) {
		setCRL()
		assert.Equal(t, x509RevocationUnknown, verify(leafAt(srv.URL+"/redirect.crl"), now).Reason)
		assert.Equal(t, 1, count("/redirect.crl"))
	})

	t.Run("Distribution points are capped", func(t *testing.T) {
		setCRL()
		var urls []string
		for i := range 5 {
			urls = append(urls, fmt.Sprintf("%s/missing-%d.crl", srv.URL, i))
		}
		assert.Equal(t, x509RevocationUnknown, verify(leafAt(urls...), now).Reason)
		tried := 0
		for i := range 5 {
			tried += count(fmt.Sprintf("/missing-%d.crl", i))
		}
		assert.Equal(t, maxCRLDistributionPoints, tried)
	})

	t.Run("One time budget per verification", func(t *testing.T) {
		setCRL()
		defer test.MockVariableValue(&setting.X509Signatures.CRLTimeout, 500*time.Millisecond)()
		sig := leafAt(srv.URL+"/slow-1.crl", srv.URL+"/slow-2.crl", srv.URL+"/slow-3.crl")
		start := time.Now()
		assert.Equal(t, x509RevocationUnknown, verify(sig, now).Reason)
		assert.Less(t, time.Since(start), 1200*time.Millisecond) // not 3 × 500 ms
	})

	t.Run("Concurrent fetches are shared", func(t *testing.T) {
		setCRL()
		var wg sync.WaitGroup
		for range 5 {
			wg.Go(func() {
				_, err := getCRL(ctx, srv.URL+"/shared.crl", ca.cert)
				assert.NoError(t, err)
			})
		}
		wg.Wait()
		assert.Equal(t, 1, count("/shared.crl"))
	})

	t.Run("Cache eviction", func(t *testing.T) {
		resetCRLCache()
		crlCache.Lock()
		for i := range maxCachedCRLs {
			expires := now.Add(time.Duration(i+1) * time.Minute)
			if i%2 == 0 {
				expires = now.Add(-time.Minute)
			}
			crlCache.m[fmt.Sprintf("ftp://old/%d", i)] = cachedCRL{expires: expires}
		}
		crlCache.Unlock()
		fetchAndCacheCRL(ctx, "ftp://new") // an unsupported location: no download
		crlCache.Lock()
		assert.Len(t, crlCache.m, maxCachedCRLs/2+1) // the expired ones went
		assert.Contains(t, crlCache.m, "ftp://new")
		for i := len(crlCache.m); i < maxCachedCRLs; i++ {
			crlCache.m[fmt.Sprintf("ftp://more/%d", i)] = cachedCRL{expires: now.Add(time.Hour)}
		}
		crlCache.Unlock()
		fetchAndCacheCRL(ctx, "ftp://newer")
		crlCache.Lock()
		defer crlCache.Unlock()
		assert.Len(t, crlCache.m, maxCachedCRLs)
		assert.NotContains(t, crlCache.m, "ftp://new") // the first to expire (a failure, a minute) went
		assert.Contains(t, crlCache.m, "ftp://old/1")
		assert.Contains(t, crlCache.m, "ftp://newer")
	})
}

// signNoAttrFor signs without signed attributes, so there is no signingTime (which the signer could backdate too).
func signNoAttrFor(t *testing.T, payload string, l *x509.Certificate, k *ecdsa.PrivateKey) string {
	sd, err := pkcs7.NewSignedData([]byte(payload))
	require.NoError(t, err)
	sd.SetDigestAlgorithm(pkcs7.OIDDigestAlgorithmSHA256)
	require.NoError(t, sd.SignWithoutAttr(l, k, pkcs7.SignerInfoConfig{}))
	sd.Detach()
	der, err := sd.Finish()
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "SIGNED MESSAGE", Bytes: der}))
}

// TestX509GoldenGpgsm verifies a commit signed by gpgsm (GnuPG 2.4, `git -c gpg.format=x509 commit -S`): a BER
// (indefinite-length) PKCS#7 signature with the signed attributes contentType, signingTime, messageDigest and
// smimeCapabilities. The CA and the leaf (user2@example.com, serial 1A2B3C, valid until 2126, no CRL) were made once
// with openssl; their keys were thrown away, only the CA certificate and the commit are kept.
func TestX509GoldenGpgsm(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := audit_model.WithSystem(db.DefaultContext, "test")
	caPEM, err := os.ReadFile("testdata/x509/golden-ca.pem")
	require.NoError(t, err)
	raw, err := os.ReadFile("testdata/x509/golden-commit.txt")
	require.NoError(t, err)
	_, err = AddX509TrustAnchor(ctx, 0, string(caPEM))
	require.NoError(t, err)

	c, err := git.CommitFromReader(nil, git.Sha1ObjectFormat.EmptyObjectID(), strings.NewReader(string(raw)))
	require.NoError(t, err)
	require.NotNil(t, c.Signature)
	assert.True(t, strings.HasPrefix(c.Signature.Signature, x509SignatureBegin+"\nMIAGCSqGSIb3DQEHAqCA"), "BER, indefinite length")

	o := commitToGitObject(c)
	v := ParseObjectWithSignature(ctx, &o)
	assert.True(t, v.Verified, v.Reason)
	require.NotNil(t, v.SigningX509)
	assert.Equal(t, "1A2B3C", v.SigningX509.Serial)
	assert.Equal(t, "CN=gitdepo golden test CA", v.SigningX509.Issuer)

	c.Signature.Payload += "x"
	v = ParseObjectWithSignature(ctx, &o)
	assert.Equal(t, x509BadSignature, v.Reason)
}
