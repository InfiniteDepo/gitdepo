// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package ssh

import (
	"crypto/dsa"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/gliderlabs/ssh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

func rsaKey(t *testing.T, bits int) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	require.NoError(t, err)
	return key
}

func pkcs1PEM(key *rsa.PrivateKey) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

func openSSHPEM(t *testing.T, key any) []byte {
	t.Helper()
	block, err := gossh.MarshalPrivateKey(key, "")
	require.NoError(t, err)
	return pem.EncodeToMemory(block)
}

func TestCheckRSAKeySize(t *testing.T) {
	small, err := gossh.NewPublicKey(&rsaKey(t, 1024).PublicKey)
	require.NoError(t, err)
	large, err := gossh.NewPublicKey(&rsaKey(t, 2048).PublicKey)
	require.NoError(t, err)

	require.ErrorContains(t, CheckRSAKeySize(small), "RSA key of 1024 bits, below the minimum of 2048")
	require.NoError(t, CheckRSAKeySize(large))
	require.NoError(t, CheckRSAKeySize(newSigner(t).PublicKey()), "only RSA keys have a minimum here")
	require.ErrorContains(t, CheckRSAKeySize(&gossh.Certificate{Key: small}), "1024 bits", "the key of a certificate")

	defer test.MockVariableValue(&setting.SSH.MinimumRSAKeySize, 3072)()
	require.ErrorContains(t, CheckRSAKeySize(large), "below the minimum of 3072")
}

func TestParseAndWriteHostKeys(t *testing.T) {
	rsaPriv := rsaKey(t, 2048)
	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	// Bitbucket's ssh-server-keys.pem: PKCS#1, here with a public key block and an OpenSSH key in the same file
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("ignored")})
	data := append(append(append(pkcs1PEM(rsaPriv), pubPEM...), openSSHPEM(t, edPriv)...), openSSHPEM(t, ecPriv)...)
	keys, err := ParseHostKeys(data)
	require.NoError(t, err)
	assert.Len(t, keys, 3)

	dir := filepath.Join(t.TempDir(), "bitbucket")
	pubs, err := WriteHostKeys(dir, keys, false)
	require.NoError(t, err)
	assert.Len(t, pubs, 3)
	for _, name := range []string{"ecdsa", "ed25519", "rsa"} {
		st, err := os.Stat(filepath.Join(dir, "ssh_host_"+name+"_key"))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), st.Mode().Perm())
		assert.FileExists(t, filepath.Join(dir, "ssh_host_"+name+"_key.pub"))
	}

	signers, err := LoadHostKeyDir(dir)
	require.NoError(t, err)
	require.Len(t, signers, 3)
	rsaPub, err := gossh.NewPublicKey(&rsaPriv.PublicKey)
	require.NoError(t, err)
	var rsaSigner gossh.Signer
	for _, s := range signers {
		if ssh.KeysEqual(s.PublicKey(), rsaPub) {
			rsaSigner = s
		}
	}
	require.NotNil(t, rsaSigner, "the imported RSA key is the same key")
	multi, ok := rsaSigner.(gossh.MultiAlgorithmSigner)
	require.True(t, ok)
	assert.Equal(t, []string{gossh.KeyAlgoRSASHA512, gossh.KeyAlgoRSASHA256}, multi.Algorithms(), "never ssh-rsa (SHA-1)")

	t.Run("refuses to replace without asking", func(t *testing.T) {
		_, err := WriteHostKeys(dir, keys, false)
		require.ErrorContains(t, err, "already holds host keys")

		only, err := ParseHostKeys(openSSHPEM(t, edPriv))
		require.NoError(t, err)
		_, err = WriteHostKeys(dir, only, true)
		require.NoError(t, err)
		signers, err := LoadHostKeyDir(dir)
		require.NoError(t, err)
		assert.Len(t, signers, 1, "the replaced set is exactly the new one")
		assert.NoFileExists(t, filepath.Join(dir, "ssh_host_rsa_key.pub"))
	})

	t.Run("refused keys", func(t *testing.T) {
		_, err := ParseHostKeys(pkcs1PEM(rsaKey(t, 1024)))
		require.ErrorContains(t, err, "below the minimum")
		_, err = ParseHostKeys(append(pkcs1PEM(rsaPriv), pkcs1PEM(rsaKey(t, 2048))...))
		require.ErrorContains(t, err, "more than one rsa host key")
		_, err = ParseHostKeys(pubPEM)
		require.ErrorContains(t, err, "no private key")
		block, err := gossh.MarshalPrivateKeyWithPassphrase(edPriv, "", []byte("secret-passphrase"))
		require.NoError(t, err)
		_, err = ParseHostKeys(pem.EncodeToMemory(block))
		require.Error(t, err, "encrypted keys")
	})

	t.Run("missing directory", func(t *testing.T) {
		signers, err := LoadHostKeyDir(filepath.Join(t.TempDir(), "none"))
		require.NoError(t, err)
		assert.Empty(t, signers)
	})
}

// hardening over a real handshake: an RSA host key and RSA client keys only sign with rsa-sha2-*
func TestLoopbackRSAAlgorithms(t *testing.T) {
	t.Cleanup(test.MockVariableValue(&setting.AppPath, "/bin/true"))
	hostSigner, err := hardenSigner(must(gossh.NewSignerFromKey(rsaKey(t, 2048))))
	require.NoError(t, err)
	clientKey := must(gossh.NewSignerFromKey(rsaKey(t, 2048)))

	srv := newServer("127.0.0.1", 0, setting.SSH.ServerCiphers, setting.SSH.ServerKeyExchanges, setting.SSH.ServerMACs, sessionHandler, []gossh.Signer{hostSigner})
	srv.PublicKeyHandler = func(ctx ssh.Context, key ssh.PublicKey) bool { return ssh.KeysEqual(key, clientKey.PublicKey()) }
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })

	connect := func(hostAlgos []string, client gossh.Signer) error {
		c, err := gossh.Dial("tcp", l.Addr().String(), &gossh.ClientConfig{
			User:              "git",
			Auth:              []gossh.AuthMethod{gossh.PublicKeys(client)},
			HostKeyCallback:   gossh.FixedHostKey(hostSigner.PublicKey()),
			HostKeyAlgorithms: hostAlgos,
		})
		if err == nil {
			c.Close()
		}
		return err
	}

	require.NoError(t, connect([]string{gossh.KeyAlgoRSASHA256}, clientKey))
	require.NoError(t, connect([]string{gossh.KeyAlgoRSASHA512}, clientKey))
	require.Error(t, connect([]string{gossh.KeyAlgoRSA}, clientKey), "the host key never signs with SHA-1")

	sha1Client, err := gossh.NewSignerWithAlgorithms(clientKey.(gossh.AlgorithmSigner), []string{gossh.KeyAlgoRSA})
	require.NoError(t, err)
	require.Error(t, connect(nil, sha1Client), "a SHA-1 client signature is refused")
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestHardenSignerRefusesDSA(t *testing.T) {
	var params dsa.Parameters
	require.NoError(t, dsa.GenerateParameters(&params, rand.Reader, dsa.L1024N160))
	key := &dsa.PrivateKey{PublicKey: dsa.PublicKey{Parameters: params}}
	require.NoError(t, dsa.GenerateKey(key, rand.Reader))
	signer, err := gossh.NewSignerFromKey(key)
	require.NoError(t, err)
	_, err = hardenSigner(signer)
	require.ErrorContains(t, err, "ssh-dss host keys are refused")
}

// SSH_SERVER_ALLOW_SHA1_RSA lets old clients sign in and check the host key with SHA-1, and refusals are logged
func TestLoopbackAllowSHA1RSA(t *testing.T) {
	t.Cleanup(test.MockVariableValue(&setting.AppPath, "/bin/true"))
	clientKey := must(gossh.NewSignerFromKey(rsaKey(t, 2048)))
	sha1Client, err := gossh.NewSignerWithAlgorithms(clientKey.(gossh.AlgorithmSigner), []string{gossh.KeyAlgoRSA})
	require.NoError(t, err)
	hostKey := must(gossh.NewSignerFromKey(rsaKey(t, 2048)))

	serve := func(t *testing.T) string {
		hostSigner, err := hardenSigner(hostKey)
		require.NoError(t, err)
		srv := newServer("127.0.0.1", 0, setting.SSH.ServerCiphers, setting.SSH.ServerKeyExchanges, setting.SSH.ServerMACs, sessionHandler, []gossh.Signer{hostSigner})
		srv.PublicKeyHandler = func(ctx ssh.Context, key ssh.PublicKey) bool { return ssh.KeysEqual(key, clientKey.PublicKey()) }
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		go srv.Serve(l)
		t.Cleanup(func() { srv.Close() })
		return l.Addr().String()
	}
	connect := func(addr string, hostAlgos []string) error {
		c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
			User:              "git",
			Auth:              []gossh.AuthMethod{gossh.PublicKeys(sha1Client)},
			HostKeyCallback:   gossh.FixedHostKey(hostKey.PublicKey()),
			HostKeyAlgorithms: hostAlgos,
		})
		if err == nil {
			c.Close()
		}
		return err
	}

	t.Run("off", func(t *testing.T) {
		lc, cleanup := test.NewLogChecker("ssh", log.WARN)
		defer cleanup()
		lc.Filter(`refused: ssh: algorithm "ssh-rsa" not accepted`)
		require.Error(t, connect(serve(t), nil))
		filtered, _ := lc.Check(time.Second)
		assert.True(t, filtered[0], "the refused algorithm is logged")
	})
	t.Run("on", func(t *testing.T) {
		defer test.MockVariableValue(&setting.SSH.AllowSHA1RSA, true)()
		addr := serve(t)
		require.NoError(t, connect(addr, nil))
		require.NoError(t, connect(addr, []string{gossh.KeyAlgoRSA}), "the host key signs with SHA-1 too")
	})
}

// certContext is the connection of a user signing in with a certificate.
type certContext struct{ *stubContext }

func (certContext) User() string { return setting.SSH.BuiltinServerUser }

func TestAuthenticateCertificateHardening(t *testing.T) {
	ca := must(gossh.NewSignerFromKey(rsaKey(t, 2048)))
	defer test.MockVariableValue(&setting.SSH.TrustedUserCAKeys, []string{string(gossh.MarshalAuthorizedKey(ca.PublicKey()))})()
	defer test.MockVariableValue(&setting.SSH.TrustedUserCAKeysParsed, []gossh.PublicKey{ca.PublicKey()})()

	cert := func(t *testing.T, signer gossh.Signer) *gossh.Certificate {
		c := &gossh.Certificate{Key: newSigner(t).PublicKey(), CertType: gossh.UserCert, ValidPrincipals: []string{"user2"}, ValidBefore: gossh.CertTimeInfinity}
		require.NoError(t, c.SignCert(rand.Reader, signer))
		return c
	}
	check := func(t *testing.T, c *gossh.Certificate, message string) {
		lc, cleanup := test.NewLogChecker("ssh", log.WARN)
		defer cleanup()
		lc.Filter(message)
		assert.False(t, authenticateKey(certContext{newStubContext("198.51.100.9")}, c))
		filtered, _ := lc.Check(time.Second)
		assert.True(t, filtered[0], message)
	}

	sha1CA, err := gossh.NewSignerWithAlgorithms(ca.(gossh.AlgorithmSigner), []string{gossh.KeyAlgoRSA})
	require.NoError(t, err)
	check(t, cert(t, sha1CA), "Certificate Rejected: signed with SHA-1")
	check(t, cert(t, must(gossh.NewSignerFromKey(rsaKey(t, 1024)))), "Certificate Rejected: its authority's key: RSA key of 1024 bits")
}

// A second instance that shares the directory leaves the first one's host key in place.
func TestGenKeyPairKeepsExistingKey(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "gitea.rsa")
	require.NoError(t, GenKeyPair(keyPath))
	first, err := os.ReadFile(keyPath)
	require.NoError(t, err)
	require.NoError(t, GenKeyPair(keyPath))
	again, err := os.ReadFile(keyPath)
	require.NoError(t, err)
	assert.Equal(t, first, again)
}
