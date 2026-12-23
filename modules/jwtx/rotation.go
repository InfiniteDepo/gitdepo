// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package jwtx

import (
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"forgejo.org/modules/log"
	"forgejo.org/modules/util"
)

// A rotation writes the new key to the key file at once with a Sign-From PEM header, so every instance publishes it
// before any instance signs with it, and keeps the old key next to the key file as
// <key file>.previous.<retire unix time>.<algorithm>.<random> with a Sign-Until header: it signs until the new key
// takes over and verifies the tokens it signed until it retires. Instances that share the directory all see both.

const (
	headerSignFrom  = "Sign-From"
	headerSignUntil = "Sign-Until"
)

// RotatingSigningKey is a key with the times it signs: from SignFrom (zero: always) until SignUntil (zero: until a
// later key takes over). A previous key verifies the tokens it signed until RetireAt.
type RotatingSigningKey struct {
	SigningKey
	SignFrom, SignUntil, RetireAt time.Time
}

func previousKeyPrefix(keyPath string) string {
	return filepath.Base(keyPath) + ".previous."
}

func unixHeader(headers map[string]string, name string) (time.Time, error) {
	v, ok := headers[name]
	if !ok {
		return time.Time{}, nil
	}
	sec, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid %s header %q", name, v)
	}
	return time.Unix(sec, 0), nil
}

// LoadRotatingSigningKey loads the private key at path with its Sign-From and Sign-Until headers, never creating one.
func LoadRotatingSigningKey(path, algorithm string) (RotatingSigningKey, error) {
	bytes, err := os.ReadFile(path)
	if err != nil {
		return RotatingSigningKey{}, err
	}
	block, _ := pem.Decode(bytes)
	if block == nil || block.Type != "PRIVATE KEY" {
		return RotatingSigningKey{}, fmt.Errorf("no PRIVATE KEY found in %s", path)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return RotatingSigningKey{}, err
	}
	signingKey, err := CreateSigningKey(algorithm, key)
	if err != nil {
		return RotatingSigningKey{}, err
	}
	k := RotatingSigningKey{SigningKey: signingKey}
	if k.SignFrom, err = unixHeader(block.Headers, headerSignFrom); err != nil {
		return RotatingSigningKey{}, err
	}
	if k.SignUntil, err = unixHeader(block.Headers, headerSignUntil); err != nil {
		return RotatingSigningKey{}, err
	}
	return k, nil
}

// LoadPreviousSigningKeys returns the rotated keys of keyPath that are not retired at now, and removes the files of
// the retired ones. A file that can't be read is logged and skipped.
func LoadPreviousSigningKeys(keyPath string, now time.Time) ([]RotatingSigningKey, error) {
	dir := filepath.Dir(keyPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	prefix := previousKeyPrefix(keyPath)
	var keys []RotatingSigningKey
	for _, entry := range entries {
		rest, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok || entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		parts := strings.Split(rest, ".")
		if len(parts) != 3 {
			log.Warn("Ignoring %s: not a rotated key file", path)
			continue
		}
		retireUnix, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil {
			log.Warn("Ignoring %s: not a rotated key file", path)
			continue
		}
		retireAt := time.Unix(retireUnix, 0)
		if !now.Before(retireAt) {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				log.Error("Unable to remove the retired key %s: %v", path, err)
			}
			continue
		}
		key, err := LoadRotatingSigningKey(path, parts[1])
		if err != nil {
			log.Error("Ignoring the rotated key %s: %v", path, err)
			continue
		}
		key.RetireAt = retireAt
		keys = append(keys, key)
	}
	return keys, nil
}

// RotateAsymmetricKey replaces the key at keyPath with a new one of algorithm that signs from signFrom, and keeps the
// old one as a previous key that signs until signFrom and retires at retireAt. A reader of keyPath sees the old key
// or the new one, never a partial file, and the old key is kept before it is replaced.
func RotateAsymmetricKey(keyPath, algorithm string, signFrom, retireAt time.Time) (old, current SigningKey, err error) {
	if !IsValidAsymmetricAlgorithm(algorithm) {
		return nil, nil, ErrInvalidAlgorithmType{Algorithm: algorithm}
	}
	oldKey, err := LoadRotatingSigningKey(keyPath, algorithm)
	if err != nil {
		return nil, nil, err
	}
	oldPEM, err := pemWithHeader(oldKey.SignKey(), headerSignUntil, signFrom)
	if err != nil {
		return nil, nil, err
	}
	newPEM, err := generateAsymmetricKeyPEM(algorithm)
	if err != nil {
		return nil, nil, err
	}
	block, _ := pem.Decode(newPEM)
	block.Headers = map[string]string{headerSignFrom: strconv.FormatInt(signFrom.Unix(), 10)}
	newPEM = pem.EncodeToMemory(block)

	dir := filepath.Dir(keyPath)
	previous := filepath.Join(dir, fmt.Sprintf("%s%d.%s.%s", previousKeyPrefix(keyPath), retireAt.Unix(), algorithm, hex.EncodeToString(util.CryptoRandomBytes(8))))
	if created, err := util.CreateFileExclusive(previous, oldPEM, 0o600); err != nil {
		return nil, nil, err
	} else if !created {
		return nil, nil, fmt.Errorf("%s already exists", previous)
	}

	tmp, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(keyPath)+"-*")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = util.Remove(tmp.Name()) }()
	if _, err := tmp.Write(newPEM); err != nil {
		_ = tmp.Close()
		return nil, nil, err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return nil, nil, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return nil, nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, nil, err
	}
	if err := os.Rename(tmp.Name(), keyPath); err != nil {
		return nil, nil, err
	}

	newKey, err := LoadRotatingSigningKey(keyPath, algorithm)
	return oldKey.SigningKey, newKey.SigningKey, err
}

func pemWithHeader(key any, header string, t time.Time) ([]byte, error) {
	bytes, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Headers: map[string]string{header: strconv.FormatInt(t.Unix(), 10)}, Bytes: bytes}), nil
}
