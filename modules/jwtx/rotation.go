// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package jwtx

import (
	"encoding/hex"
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

// A rotated key is kept next to the key file as <key file>.previous.<retire unix time>.<algorithm>.<random>, so
// verifiers can still find it until every token it signed has expired. Instances that share the directory all see it.

// PreviousSigningKey is a key that signed tokens before a rotation; it verifies them until RetireAt.
type PreviousSigningKey struct {
	SigningKey
	RetireAt time.Time
}

func previousKeyPrefix(keyPath string) string {
	return filepath.Base(keyPath) + ".previous."
}

// LoadAsymmetricSigningKey loads the private key at keyPath, never creating one.
func LoadAsymmetricSigningKey(keyPath, algorithm string) (SigningKey, error) {
	key, err := loadPrivateKey(keyPath)
	if err != nil {
		return nil, err
	}
	return CreateSigningKey(algorithm, key)
}

// LoadPreviousSigningKeys returns the rotated keys of keyPath that are not retired at now, and removes the files of
// the retired ones. A file that can't be read is logged and skipped.
func LoadPreviousSigningKeys(keyPath string, now time.Time) ([]PreviousSigningKey, error) {
	dir := filepath.Dir(keyPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	prefix := previousKeyPrefix(keyPath)
	var keys []PreviousSigningKey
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
		key, err := LoadAsymmetricSigningKey(path, parts[1])
		if err != nil {
			log.Error("Ignoring the rotated key %s: %v", path, err)
			continue
		}
		keys = append(keys, PreviousSigningKey{SigningKey: key, RetireAt: retireAt})
	}
	return keys, nil
}

// RotateAsymmetricKey replaces the key at keyPath with a new one of algorithm and keeps the old one as a previous key
// until retireAt. A reader of keyPath sees the old key or the new one, never a partial file, and the old key is kept
// before it is replaced.
func RotateAsymmetricKey(keyPath, algorithm string, retireAt time.Time) (old, current SigningKey, err error) {
	if !IsValidAsymmetricAlgorithm(algorithm) {
		return nil, nil, ErrInvalidAlgorithmType{Algorithm: algorithm}
	}
	oldPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, nil, err
	}
	if old, err = LoadAsymmetricSigningKey(keyPath, algorithm); err != nil {
		return nil, nil, err
	}
	newPEM, err := generateAsymmetricKeyPEM(algorithm)
	if err != nil {
		return nil, nil, err
	}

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

	current, err = LoadAsymmetricSigningKey(keyPath, algorithm)
	return old, current, err
}
