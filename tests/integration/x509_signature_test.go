// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strings"
	"testing"
	"time"

	asymkey_model "forgejo.org/models/asymkey"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"

	"github.com/smallstep/pkcs7"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// x509TestCert creates a certificate signed by parent (self-signed when parent is nil); keys exist only in the test.
func x509TestCert(t *testing.T, tmpl, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	tmpl.SerialNumber = serial
	tmpl.NotBefore, tmpl.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour)
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert, key
}

func TestX509SignedCommits(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		defer test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback")()

		root, rootKey := x509TestCert(t, &x509.Certificate{
			Subject: pkix.Name{CommonName: "x509 integration root"}, IsCA: true, BasicConstraintsValid: true,
			KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		}, nil, nil)
		var revoked []x509.RevocationListEntry
		crlServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
				Number: big.NewInt(time.Now().UnixNano()), ThisUpdate: time.Now().Add(-time.Minute), NextUpdate: time.Now().Add(time.Hour),
				RevokedCertificateEntries: revoked,
			}, root, rootKey)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(der)
		}))
		defer crlServer.Close()
		// CRLs are cached per URL, so a leaf revoked later names a CRL path of its own
		leafFor := func(email, crlPath string) (*x509.Certificate, *ecdsa.PrivateKey) {
			return x509TestCert(t, &x509.Certificate{
				Subject: pkix.Name{CommonName: "user two"}, EmailAddresses: []string{email},
				KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageEmailProtection},
				CRLDistributionPoints: []string{crlServer.URL + crlPath},
			}, root, rootKey)
		}
		sign := func(payload string, leaf *x509.Certificate, key *ecdsa.PrivateKey) string {
			sd, err := pkcs7.NewSignedData([]byte(payload))
			require.NoError(t, err)
			sd.SetDigestAlgorithm(pkcs7.OIDDigestAlgorithmSHA256)
			require.NoError(t, sd.AddSigner(leaf, key, pkcs7.SignerInfoConfig{}))
			sd.Detach()
			der, err := sd.Finish()
			require.NoError(t, err)
			return string(pem.EncodeToMemory(&pem.Block{Type: "SIGNED MESSAGE", Bytes: der}))
		}

		admin := loginUser(t, "user1")
		t.Run("Admin adds the CA certificate", func(t *testing.T) {
			pemRoot := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}))
			admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/signing/x509", map[string]string{"certificate": pemRoot}), http.StatusSeeOther)
			resp := admin.MakeRequest(t, NewRequest(t, "GET", "/admin/signing/x509"), http.StatusOK)
			assert.Contains(t, resp.Body.String(), "CN=x509 integration root")
			assert.Equal(t, 1, unittest.GetCount(t, &asymkey_model.X509TrustAnchor{}))

			// a second add is refused with a message, not stored twice
			admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/signing/x509", map[string]string{"certificate": pemRoot}), http.StatusSeeOther)
			assert.Equal(t, 1, unittest.GetCount(t, &asymkey_model.X509TrustAnchor{}))

			// only site admins
			loginUser(t, "user2").MakeRequest(t, NewRequest(t, "GET", "/admin/signing/x509"), http.StatusForbidden)
		})

		apiCtx := NewAPITestContext(t, "user2", "x509-signed", auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteUser)
		t.Run("Create repository", doAPICreateRepository(apiCtx, nil, git.Sha1ObjectFormat))
		repo, err := repo_model.GetRepositoryByOwnerAndName(db.DefaultContext, "user2", "x509-signed")
		require.NoError(t, err)
		require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, &git_model.ProtectedBranch{
			RepoID: repo.ID, RuleName: repo.DefaultBranch, CanPush: true, RequireSignedCommits: true,
		}, git_model.WhitelistOptions{}))

		dstPath := t.TempDir()
		cloneURL, _ := url.Parse(u.String())
		cloneURL.Path = "/user2/x509-signed.git"
		cloneURL.User = url.UserPassword("user2", userPassword)
		t.Run("Clone", doGitClone(dstPath, cloneURL))
		gitOut := func(stdin string, args ...string) (string, error) {
			cmd := git.NewCommand(git.DefaultContext, git.ToTrustedCmdArgs(args)...)
			var sb strings.Builder
			var errb strings.Builder
			err := cmd.Run(&git.RunOpts{Dir: dstPath, Stdin: strings.NewReader(stdin), Stdout: &sb, Stderr: &errb})
			if err != nil {
				return "", fmt.Errorf("%w: %s", err, errb.String())
			}
			return strings.TrimSpace(sb.String()), nil
		}
		head, err := gitOut("", "rev-parse", "HEAD")
		require.NoError(t, err)
		tree, err := gitOut("", "rev-parse", "HEAD^{tree}")
		require.NoError(t, err)

		// signedCommit writes a commit object with the X.509 signature in its gpgsig header, as git -c gpg.format=x509 does
		signedCommit := func(parent, msg string, leaf *x509.Certificate, key *ecdsa.PrivateKey) string {
			now := time.Now().Unix()
			payload := fmt.Sprintf("tree %s\nparent %s\nauthor User Two <user2@example.com> %d +0000\ncommitter User Two <user2@example.com> %d +0000\n\n%s\n", tree, parent, now, now, msg)
			sig := strings.TrimSuffix(sign(payload, leaf, key), "\n")
			header, body, _ := strings.Cut(payload, "\n\n")
			sha, err := gitOut(header+"\ngpgsig "+strings.ReplaceAll(sig, "\n", "\n ")+"\n\n"+body, "hash-object", "-t", "commit", "-w", "--stdin")
			require.NoError(t, err)
			return sha
		}
		push := func(refspec string) error {
			_, err := gitOut("", "push", "origin", refspec)
			return err
		}

		leaf, key := leafFor("user2@example.com", "/root.crl")
		var signedSHA string
		t.Run("Require signed commits accepts X.509", func(t *testing.T) {
			signedSHA = signedCommit(head, "x509 signed", leaf, key)
			require.NoError(t, push(signedSHA+":refs/heads/"+repo.DefaultBranch))

			resp := loginUser(t, "user2").MakeRequest(t, NewRequest(t, "GET", path.Join("/user2/x509-signed/commit", signedSHA)), http.StatusOK)
			body := resp.Body.String()
			assert.Contains(t, body, "isVerified")
			assert.Contains(t, body, "CN=user two")
			assert.Contains(t, body, "CN=x509 integration root")
			assert.Contains(t, body, strings.ToUpper(leaf.SerialNumber.Text(16)))
		})

		t.Run("Unsigned commit refused", func(t *testing.T) {
			unsigned, err := gitOut("", "commit-tree", tree, "-p", signedSHA, "-m", "unsigned")
			require.NoError(t, err)
			require.Error(t, push(unsigned+":refs/heads/"+repo.DefaultBranch))
		})

		t.Run("Email mismatch refused", func(t *testing.T) {
			other, otherKey := leafFor("someone@example.com", "/root.crl")
			require.Error(t, push(signedCommit(signedSHA, "wrong email", other, otherKey)+":refs/heads/"+repo.DefaultBranch))
		})

		t.Run("Revoked certificate refused", func(t *testing.T) {
			l, k := leafFor("user2@example.com", "/revoked.crl")
			revoked = append(revoked, x509.RevocationListEntry{SerialNumber: l.SerialNumber, RevocationTime: time.Now()})
			require.Error(t, push(signedCommit(signedSHA, "revoked", l, k)+":refs/heads/"+repo.DefaultBranch))
		})

		t.Run("Signed tag", func(t *testing.T) {
			payload := fmt.Sprintf("object %s\ntype commit\ntag v1\ntagger User Two <user2@example.com> %d +0000\n\nrelease\n", signedSHA, time.Now().Unix())
			tagSHA, err := gitOut(payload+sign(payload, leaf, key), "mktag")
			require.NoError(t, err)
			_, err = gitOut("", "update-ref", "refs/tags/v1", tagSHA)
			require.NoError(t, err)
			require.NoError(t, push("refs/tags/v1"))

			var tag api.AnnotatedTag
			DecodeJSON(t, MakeRequest(t, NewRequestf(t, "GET", "/api/v1/repos/user2/x509-signed/git/tags/%s", tagSHA).AddTokenAuth(apiCtx.Token), http.StatusOK), &tag)
			require.NotNil(t, tag.Verification)
			assert.True(t, tag.Verification.Verified, tag.Verification.Reason)
			assert.Equal(t, "release\n", tag.Message)
		})
	})
}
