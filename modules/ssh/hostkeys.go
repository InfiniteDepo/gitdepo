// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package ssh

import (
	"crypto/rsa"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"

	gossh "golang.org/x/crypto/ssh"
)

// hostKeyPattern names the host key files of a host key directory, like OpenSSH's /etc/ssh.
const hostKeyPattern = "ssh_host_*_key"

// hostKeyTypes are the host key types a directory can hold, with their file name part.
var hostKeyTypes = map[string]string{
	gossh.KeyAlgoRSA:      "rsa",
	gossh.KeyAlgoECDSA256: "ecdsa",
	gossh.KeyAlgoECDSA384: "ecdsa",
	gossh.KeyAlgoECDSA521: "ecdsa",
	gossh.KeyAlgoED25519:  "ed25519",
}

// CheckRSAKeySize refuses an RSA key, or a certificate of one, below SSH_SERVER_MINIMUM_RSA_KEY_SIZE.
func CheckRSAKeySize(key gossh.PublicKey) error {
	if cert, ok := key.(*gossh.Certificate); ok {
		key = cert.Key
	}
	ck, ok := key.(gossh.CryptoPublicKey)
	if !ok {
		return nil
	}
	rk, ok := ck.CryptoPublicKey().(*rsa.PublicKey)
	if !ok {
		return nil
	}
	if bits := rk.N.BitLen(); bits < setting.SSH.MinimumRSAKeySize {
		return fmt.Errorf("RSA key of %d bits, below the minimum of %d", bits, setting.SSH.MinimumRSAKeySize)
	}
	return nil
}

// hardenSigner makes an RSA host key sign with rsa-sha2-512 and rsa-sha2-256 only, never SHA-1 (ssh-rsa), and refuses
// one below the minimum size, and any type but RSA, ECDSA and Ed25519.
func hardenSigner(signer gossh.Signer) (gossh.Signer, error) {
	if _, ok := hostKeyTypes[signer.PublicKey().Type()]; !ok { // DSA (ssh-dss) above all
		return nil, fmt.Errorf("%s host keys are refused", signer.PublicKey().Type())
	}
	if err := CheckRSAKeySize(signer.PublicKey()); err != nil {
		return nil, err
	}
	if signer.PublicKey().Type() != gossh.KeyAlgoRSA {
		return signer, nil
	}
	as, ok := signer.(gossh.AlgorithmSigner)
	if !ok {
		return nil, errors.New("the RSA key can't choose its signature algorithm")
	}
	algos := []string{gossh.KeyAlgoRSASHA512, gossh.KeyAlgoRSASHA256}
	if setting.SSH.AllowSHA1RSA {
		algos = append(algos, gossh.KeyAlgoRSA) // old clients can't check an rsa-sha2 host key signature either
	}
	return gossh.NewSignerWithAlgorithms(as, algos)
}

// loadHostKey reads a private host key file.
func loadHostKey(file string) (gossh.Signer, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	signer, err := gossh.ParsePrivateKey(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	signer, err = hardenSigner(signer)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return signer, nil
}

// LoadHostKeyDir loads the host keys of a directory (ssh_host_<type>_key), none if it doesn't exist.
func LoadHostKeyDir(dir string) ([]gossh.Signer, error) {
	files, err := filepath.Glob(filepath.Join(dir, hostKeyPattern))
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	signers := make([]gossh.Signer, 0, len(files))
	for _, file := range files {
		signer, err := loadHostKey(file)
		if err != nil {
			return nil, err
		}
		signers = append(signers, signer)
	}
	return signers, nil
}

// ParseHostKeys reads every private key of PEM data (Bitbucket's ssh-server-keys.pem, OpenSSH key files): RSA of at
// least the minimum size, ECDSA or Ed25519, one per type. Encrypted keys are refused.
func ParseHostKeys(data []byte) (map[string]any, error) {
	keys := map[string]any{}
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			break
		}
		if !strings.HasSuffix(block.Type, "PRIVATE KEY") {
			continue
		}
		raw, err := gossh.ParseRawPrivateKey(pem.EncodeToMemory(block))
		if err != nil {
			return nil, err
		}
		signer, err := gossh.NewSignerFromKey(raw)
		if err != nil {
			return nil, err
		}
		name, ok := hostKeyTypes[signer.PublicKey().Type()]
		if !ok {
			return nil, fmt.Errorf("unsupported host key type %s", signer.PublicKey().Type())
		}
		if err := CheckRSAKeySize(signer.PublicKey()); err != nil {
			return nil, err
		}
		if _, ok := keys[name]; ok {
			return nil, fmt.Errorf("more than one %s host key", name)
		}
		keys[name] = raw
	}
	if len(keys) == 0 {
		return nil, errors.New("no private key found")
	}
	return keys, nil
}

// WriteHostKeys writes the keys of ParseHostKeys to dir as ssh_host_<type>_key (with a .pub file), and returns their
// public keys. With replace false it refuses a directory that already holds host keys; with replace true the new keys
// replace them, and old keys of other types are removed after, so the directory holds exactly the new set.
func WriteHostKeys(dir string, keys map[string]any, replace bool) ([]gossh.PublicKey, error) {
	existing, err := filepath.Glob(filepath.Join(dir, hostKeyPattern))
	if err != nil {
		return nil, err
	}
	if len(existing) > 0 && !replace {
		return nil, fmt.Errorf("%s already holds host keys; use --replace to replace them", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}

	names := make([]string, 0, len(keys))
	for name := range keys {
		names = append(names, name)
	}
	slices.Sort(names)
	pubs := make([]gossh.PublicKey, 0, len(keys))
	for _, name := range names {
		block, err := gossh.MarshalPrivateKey(keys[name], "")
		if err != nil {
			return nil, err
		}
		signer, err := gossh.NewSignerFromKey(keys[name])
		if err != nil {
			return nil, err
		}
		file := filepath.Join(dir, "ssh_host_"+name+"_key")
		if err := writeFileAtomic(file, pem.EncodeToMemory(block), 0o600); err != nil {
			return nil, err
		}
		if err := writeFileAtomic(file+".pub", gossh.MarshalAuthorizedKey(signer.PublicKey()), 0o644); err != nil {
			return nil, err
		}
		pubs = append(pubs, signer.PublicKey())
	}

	// the old keys of types the new set lacks go only once the new ones are written, so that a failure never leaves
	// the directory without keys
	for _, file := range existing {
		if slices.ContainsFunc(names, func(name string) bool { return filepath.Base(file) == "ssh_host_"+name+"_key" }) {
			continue
		}
		if err := util.Remove(file); err != nil {
			return nil, err
		}
		if err := util.Remove(file + ".pub"); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}
	return pubs, nil
}

// writeFileAtomic writes through a temporary file and a rename, so that a server starting meanwhile never reads half
// a key.
func writeFileAtomic(file string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(file), ".tmp-"+filepath.Base(file)+"-*")
	if err != nil {
		return err
	}
	defer func() { _ = util.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}
