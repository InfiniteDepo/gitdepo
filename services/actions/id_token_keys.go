// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"
	"fmt"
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

// idTokenKeyRetry is how often an instance tries again to read keys it could not read, or that hold no key a token
// names: a token from an instance whose clock is ahead may use a new key a little before this one signs with it.
const idTokenKeyRetry = 5 * time.Second

// IDTokenKeySet holds the key file's key and the rotated keys that still verify the tokens they signed, as read at
// Loaded.
type IDTokenKeySet struct {
	Current  jwtx.RotatingSigningKey
	Previous []jwtx.RotatingSigningKey
	Loaded   time.Time
}

// Keys returns the keys to publish at now: the key file's one first (also before it signs, so every instance knows
// it before a token uses it), then the previous ones not retired.
func (s *IDTokenKeySet) Keys(now time.Time) []jwtx.SigningKey {
	keys := []jwtx.SigningKey{s.Current.SigningKey}
	for _, p := range s.Previous {
		if now.Before(p.RetireAt) && !slices.ContainsFunc(keys, func(k jwtx.SigningKey) bool { return k.ID() == p.ID() }) {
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

// Signing returns the key that signs at now: the key file's one once its Sign-From has passed, before that the
// previous key whose Sign-Until is the next to come (the one it replaces; after several rotations in a row, each key
// signs in turn).
func (s *IDTokenKeySet) Signing(now time.Time) jwtx.SigningKey {
	if !now.Before(s.Current.SignFrom) {
		return s.Current.SigningKey
	}
	var next *jwtx.RotatingSigningKey
	for i := range s.Previous {
		p := &s.Previous[i]
		if now.Before(p.SignUntil) && now.Before(p.RetireAt) && (next == nil || p.SignUntil.Before(next.SignUntil)) {
			next = p
		}
	}
	if next == nil {
		return s.Current.SigningKey
	}
	return next.SigningKey
}

var idTokenKeys struct {
	path, algorithm string
	set             atomic.Pointer[IDTokenKeySet]
	mu              sync.Mutex // one reload at a time; guards the times below
	failed          time.Time  // last reload that failed
	forced          time.Time  // last reload for an unknown key ID
}

// InitIDTokenKeys loads (or creates) the ID token signing key and the rotated keys next to it.
func InitIDTokenKeys() error {
	cfg := setting.Actions.IDTokenKeyCfg.Signing
	idTokenKeys.path, idTokenKeys.algorithm = *cfg.PrivateKeyPath, cfg.Algorithm
	if _, err := jwtx.InitSigningKey(&setting.Actions.IDTokenKeyCfg.Signing); err != nil {
		return err
	}
	return reloadIDTokenKeys(time.Now())
}

func loadIDTokenKeySet(path, algorithm string, now time.Time) (*IDTokenKeySet, error) {
	current, err := jwtx.LoadRotatingSigningKey(path, algorithm)
	if err != nil {
		return nil, err
	}
	previous, err := jwtx.LoadPreviousSigningKeys(path, now)
	if err != nil {
		return nil, err
	}
	return &IDTokenKeySet{Current: current, Previous: previous, Loaded: now}, nil
}

// reloadIDTokenKeys reads the key files; the caller holds mu, or nobody else uses the keys yet.
func reloadIDTokenKeys(now time.Time) error {
	set, err := loadIDTokenKeySet(idTokenKeys.path, idTokenKeys.algorithm, now)
	if err != nil {
		idTokenKeys.failed = now
		return err
	}
	idTokenKeys.set.Store(set)
	return nil
}

// usableIDTokenKeys returns the loaded keys unless they are too old to trust: a reload that keeps failing must not
// leave an instance signing with, or accepting, keys that were rotated or retired meanwhile.
func usableIDTokenKeys(now time.Time) (*IDTokenKeySet, error) {
	set := idTokenKeys.set.Load()
	if set == nil {
		return nil, errors.New("the Actions ID token keys are not loaded")
	}
	if now.Sub(set.Loaded) >= idTokenKeyRetireMargin {
		return nil, fmt.Errorf("the Actions ID token keys could not be read since %s", set.Loaded.UTC().Format(time.RFC3339))
	}
	return set, nil
}

// IDTokenKeys returns the ID token keys, read from disk again when they are IDTokenKeyReload old: the caller waits
// for the reload, so an instance never uses keys older than that while the files can be read.
func IDTokenKeys() (*IDTokenKeySet, error) {
	if set := idTokenKeys.set.Load(); set != nil && time.Since(set.Loaded) < IDTokenKeyReload {
		return set, nil
	}
	idTokenKeys.mu.Lock()
	defer idTokenKeys.mu.Unlock()
	now := time.Now()
	if set := idTokenKeys.set.Load(); set != nil && now.Sub(set.Loaded) < IDTokenKeyReload {
		return set, nil // reloaded while this one waited
	}
	if now.Sub(idTokenKeys.failed) >= idTokenKeyRetry {
		if err := reloadIDTokenKeys(now); err != nil {
			log.Error("Unable to reload the Actions ID token keys: %v", err)
		}
	}
	return usableIDTokenKeys(now)
}

// IDTokenKey returns the published key kid. A kid this instance doesn't know (another instance read a rotation first)
// makes it read the keys again, at most once every idTokenKeyRetry, and look again; nil if there is none.
func IDTokenKey(kid string) (jwtx.SigningKey, error) {
	set, err := IDTokenKeys()
	if err != nil {
		return nil, err
	}
	if key := set.Key(kid, time.Now()); key != nil {
		return key, nil
	}
	idTokenKeys.mu.Lock()
	defer idTokenKeys.mu.Unlock()
	now := time.Now()
	if now.Sub(idTokenKeys.forced) >= idTokenKeyRetry {
		idTokenKeys.forced = now
		if err := reloadIDTokenKeys(now); err != nil {
			log.Error("Unable to reload the Actions ID token keys: %v", err)
		}
	}
	if set, err = usableIDTokenKeys(now); err != nil {
		return nil, err
	}
	return set.Key(kid, now), nil
}

// IDTokenKeyRetireAt is when a key rotated at now leaves the JWKS: it signs until IDTokenKeyReload has passed (when
// every instance has read the new key), then every token it signed expires, plus the clock skew margin.
func IDTokenKeyRetireAt(now time.Time) time.Time {
	return now.Add(IDTokenKeyReload + time.Duration(setting.Actions.IDTokenExpirationTime)*time.Second + idTokenKeyRetireMargin)
}

// RotateIDTokenKey replaces the ID token signing key. The new key is published at once and signs after
// IDTokenKeyReload, when every instance knows it; the old key signs until then and stays published until
// IDTokenKeyRetireAt, so tokens it signed keep verifying until they expire, and is then removed by the next reload.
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
	signFrom, retireAt := now.Add(IDTokenKeyReload), IDTokenKeyRetireAt(now)
	old, current, err := jwtx.RotateAsymmetricKey(idTokenKeys.path, idTokenKeys.algorithm, signFrom, retireAt)
	if err != nil {
		return "", "", time.Time{}, err
	}
	if err := reloadIDTokenKeys(now); err != nil {
		return "", "", time.Time{}, err
	}
	log.Info("Rotated the Actions ID token key %s to %s, which signs from %s; the old key is published until %s", old.ID(), current.ID(), signFrom.UTC().Format(time.RFC3339), retireAt.UTC().Format(time.RFC3339))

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
		idTokenKeys.failed, idTokenKeys.forced = time.Time{}, time.Time{}
		if err := reloadIDTokenKeys(time.Now()); err != nil {
			t.Fatal(err)
		}
	})
}
