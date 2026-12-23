// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/jwtx"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
)

// IDTokenKeyReload is how often an instance reads the ID token keys again, so a rotation made by another instance
// sharing the data directory takes effect everywhere within it.
const IDTokenKeyReload = time.Minute

// idTokenKeyRetireMargin is added to the token lifetime before a rotated key leaves the JWKS: the clock skew a
// relying party may allow.
const idTokenKeyRetireMargin = 5 * time.Minute

// IDTokenKeySet holds the key that signs ID tokens and the rotated keys that still verify the tokens they signed.
type IDTokenKeySet struct {
	Current  jwtx.SigningKey
	Previous []jwtx.PreviousSigningKey
}

// Keys returns the keys to publish: the current one first, then the previous ones not retired at now.
func (s *IDTokenKeySet) Keys(now time.Time) []jwtx.SigningKey {
	keys := []jwtx.SigningKey{s.Current}
	for _, p := range s.Previous {
		if now.Before(p.RetireAt) && p.ID() != s.Current.ID() {
			keys = append(keys, p.SigningKey)
		}
	}
	return keys
}

// Key returns the published key with the ID kid, or nil.
func (s *IDTokenKeySet) Key(kid string, now time.Time) jwtx.SigningKey {
	for _, key := range s.Keys(now) {
		if key.ID() == kid {
			return key
		}
	}
	return nil
}

var idTokenKeys struct {
	path, algorithm string
	set             atomic.Pointer[IDTokenKeySet]
	loaded          atomic.Int64 // unix nano of the last load
	mu              sync.Mutex   // one reload at a time
}

// InitIDTokenKeys loads (or creates) the ID token signing key and the rotated keys next to it.
func InitIDTokenKeys() error {
	cfg := setting.Actions.IDTokenKeyCfg.Signing
	idTokenKeys.path, idTokenKeys.algorithm = *cfg.PrivateKeyPath, cfg.Algorithm
	current, err := jwtx.InitSigningKey(&setting.Actions.IDTokenKeyCfg.Signing)
	if err != nil {
		return err
	}
	return storeIDTokenKeys(current, time.Now())
}

func storeIDTokenKeys(current jwtx.SigningKey, now time.Time) error {
	previous, err := jwtx.LoadPreviousSigningKeys(idTokenKeys.path, now)
	if err != nil {
		return err
	}
	idTokenKeys.set.Store(&IDTokenKeySet{Current: current, Previous: previous})
	idTokenKeys.loaded.Store(now.UnixNano())
	return nil
}

func reloadIDTokenKeys(now time.Time) error {
	current, err := jwtx.LoadAsymmetricSigningKey(idTokenKeys.path, idTokenKeys.algorithm)
	if err != nil {
		return err
	}
	return storeIDTokenKeys(current, now)
}

// IDTokenKeys returns the ID token keys, read again from disk at most every IDTokenKeyReload. When they can't be read,
// the keys loaded before stay in use.
func IDTokenKeys() *IDTokenKeySet {
	now := time.Now()
	if now.Sub(time.Unix(0, idTokenKeys.loaded.Load())) >= IDTokenKeyReload && idTokenKeys.mu.TryLock() {
		if now.Sub(time.Unix(0, idTokenKeys.loaded.Load())) >= IDTokenKeyReload {
			if err := reloadIDTokenKeys(now); err != nil {
				log.Error("Unable to reload the Actions ID token keys, keeping the loaded ones: %v", err)
				idTokenKeys.loaded.Store(now.UnixNano())
			}
		}
		idTokenKeys.mu.Unlock()
	}
	return idTokenKeys.set.Load()
}

// IDTokenKeyRetireAt is when a key rotated at now leaves the JWKS: after every token it signed has expired, also those
// signed by an instance that has not read the new key yet.
func IDTokenKeyRetireAt(now time.Time) time.Time {
	return now.Add(time.Duration(setting.Actions.IDTokenExpirationTime)*time.Second + IDTokenKeyReload + idTokenKeyRetireMargin)
}

// RotateIDTokenKey replaces the ID token signing key. The old key stays in the JWKS until IDTokenKeyRetireAt, so
// tokens it signed keep verifying until they expire, and is then removed by the next reload.
func RotateIDTokenKey(ctx context.Context) (oldKID, newKID string, retireAt time.Time, err error) {
	if idTokenKeys.path == "" {
		return "", "", time.Time{}, errors.New("the Actions ID token key is not loaded")
	}
	held, release, err := globallock.Lock(ctx, "actions_id_token_key_rotate")
	if err != nil {
		return "", "", time.Time{}, err
	}
	defer release()

	idTokenKeys.mu.Lock()
	defer idTokenKeys.mu.Unlock()

	now := time.Now()
	retireAt = IDTokenKeyRetireAt(now)
	old, current, err := jwtx.RotateAsymmetricKey(idTokenKeys.path, idTokenKeys.algorithm, retireAt)
	if err != nil {
		return "", "", time.Time{}, err
	}
	if err := storeIDTokenKeys(current, now); err != nil {
		return "", "", time.Time{}, err
	}
	log.Info("Rotated the Actions ID token key %s to %s; the old key is published until %s", old.ID(), current.ID(), retireAt.UTC().Format(time.RFC3339))

	// the files are replaced already, so an entry that can't be written is logged, not returned
	if err := audit_model.Record(held, audit_model.Event{
		Action: "admin.actions.id_token_key_rotated", Result: audit_model.ResultSuccess, TargetType: "id_token_key",
		TargetName: current.ID(), Data: map[string]any{"kid": current.ID(), "previous_kid": old.ID(), "retire_at": retireAt.Unix()},
	}); err != nil {
		log.Error("audit: %v", err)
	}
	return old.ID(), current.ID(), retireAt, nil
}

// SnapshotIDTokenKeysForTesting puts the ID token key files and the loaded keys back as they are now when the test
// ends, so a test that rotates the key leaves one key in the JWKS for the tests after it.
func SnapshotIDTokenKeysForTesting(t testing.TB) {
	keyPEM, err := os.ReadFile(idTokenKeys.path)
	if err != nil {
		t.Fatal(err)
	}
	before, err := filepath.Glob(idTokenKeys.path + ".previous.*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		idTokenKeys.mu.Lock()
		defer idTokenKeys.mu.Unlock()
		if err := os.WriteFile(idTokenKeys.path, keyPEM, 0o600); err != nil {
			t.Fatal(err)
		}
		after, _ := filepath.Glob(idTokenKeys.path + ".previous.*")
		for _, path := range after {
			if !slices.Contains(before, path) {
				_ = os.Remove(path)
			}
		}
		if err := reloadIDTokenKeys(time.Now()); err != nil {
			t.Fatal(err)
		}
	})
}
