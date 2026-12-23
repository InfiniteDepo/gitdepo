// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/jwtx"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// useIDTokenKeys points the ID token keys at a new key in a temporary directory for the test.
func useIDTokenKeys(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private.pem")
	_, err := jwtx.InitAsymmetricSigningKey(path, "RS256")
	require.NoError(t, err)
	oldPath, oldAlg, oldSet := idTokenKeys.path, idTokenKeys.algorithm, idTokenKeys.set.Load()
	t.Cleanup(func() {
		idTokenKeys.path, idTokenKeys.algorithm = oldPath, oldAlg
		idTokenKeys.set.Store(oldSet)
		idTokenKeys.failed, idTokenKeys.forced = time.Time{}, time.Time{}
	})
	idTokenKeys.path, idTokenKeys.algorithm = path, "RS256"
	idTokenKeys.failed, idTokenKeys.forced = time.Time{}, time.Time{}
	require.NoError(t, reloadIDTokenKeys(time.Now()))
	return path
}

// rotateOnDisk rotates as another instance sharing the directory would.
func rotateOnDisk(t *testing.T, path string, now time.Time) jwtx.SigningKey {
	t.Helper()
	_, current, err := jwtx.RotateAsymmetricKey(path, "RS256", now.Add(IDTokenKeyReload), IDTokenKeyRetireAt(now))
	require.NoError(t, err)
	return current
}

// An instance that read the keys before a rotation verifies every token signed after it: the new key is published at
// once but signs only after IDTokenKeyReload, by when every instance has read it.
func TestIDTokenKeyPrepublished(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	path := useIDTokenKeys(t)
	instanceB, err := loadIDTokenKeySet(path, "RS256", time.Now())
	require.NoError(t, err)

	oldKID, newKID, _, err := RotateIDTokenKey(audit_model.WithCLI(t.Context()))
	require.NoError(t, err)
	now := time.Now()
	instanceA, err := IDTokenKeys()
	require.NoError(t, err)

	assert.Equal(t, oldKID, instanceA.Signing(now).ID(), "the old key signs until every instance knows the new one")
	assert.NotNil(t, instanceB.Key(instanceA.Signing(now).ID(), now), "a token of instance A verifies on instance B")
	assert.NotNil(t, instanceA.Key(newKID, now), "the new key is published at once")

	// by the time it signs, instance B has read it as well
	later := now.Add(IDTokenKeyReload)
	assert.Equal(t, newKID, instanceA.Signing(later).ID())
	instanceB, err = loadIDTokenKeySet(path, "RS256", later)
	require.NoError(t, err)
	assert.NotNil(t, instanceB.Key(newKID, later))
	assert.NotNil(t, instanceB.Key(oldKID, later), "the old key still verifies the tokens it signed")
	assert.Equal(t, newKID, instanceB.Signing(later).ID())

	// two rotations in a row (the times are whole seconds, so 10 s apart): each key signs in turn
	newer := rotateOnDisk(t, path, now.Add(10*time.Second))
	set, err := loadIDTokenKeySet(path, "RS256", now)
	require.NoError(t, err)
	assert.Equal(t, oldKID, set.Signing(now).ID())
	assert.Equal(t, newKID, set.Signing(later).ID())
	assert.Equal(t, newer.ID(), set.Signing(later.Add(10*time.Second)).ID())
}

// Keys that are due for a reload are never handed out: the caller waits for a reload in progress.
func TestIDTokenKeysWaitForReload(t *testing.T) {
	path := useIDTokenKeys(t)
	stale := *idTokenKeys.set.Load()
	stale.Loaded = time.Now().Add(-IDTokenKeyReload)
	idTokenKeys.set.Store(&stale)
	newKey := rotateOnDisk(t, path, time.Now())

	idTokenKeys.mu.Lock()
	got := make(chan *IDTokenKeySet, 1)
	go func() {
		set, err := IDTokenKeys()
		assert.NoError(t, err)
		got <- set
	}()
	var early *IDTokenKeySet
	select {
	case early = <-got:
	case <-time.After(100 * time.Millisecond):
	}
	idTokenKeys.mu.Unlock()
	require.Nil(t, early, "handed out the keys due for a reload without waiting")
	assert.Equal(t, newKey.ID(), (<-got).Current.ID())
}

// When the key files can't be read, the loaded keys stay in use only up to the retire margin.
func TestIDTokenKeysRefuseOld(t *testing.T) {
	path := useIDTokenKeys(t)
	require.NoError(t, os.Remove(path))
	loaded := *idTokenKeys.set.Load()

	set := loaded
	set.Loaded = time.Now().Add(-IDTokenKeyReload)
	idTokenKeys.set.Store(&set)
	got, err := IDTokenKeys()
	require.NoError(t, err, "a failed reload keeps keys that are not too old")
	assert.Equal(t, loaded.Current.ID(), got.Current.ID())

	old := loaded
	old.Loaded = time.Now().Add(-idTokenKeyRetireMargin)
	idTokenKeys.set.Store(&old)
	idTokenKeys.failed = time.Time{}
	_, err = IDTokenKeys()
	require.Error(t, err)
	_, err = IDTokenKey(loaded.Current.ID())
	require.Error(t, err, "nor are they used to verify")
}

// A key ID this instance doesn't know makes it read the keys again (at most every idTokenKeyRetry) and look again.
func TestIDTokenKeyUnknownKID(t *testing.T) {
	path := useIDTokenKeys(t)
	rotated := rotateOnDisk(t, path, time.Now()) // by another instance, after this one read the keys

	key, err := IDTokenKey(rotated.ID())
	require.NoError(t, err)
	require.NotNil(t, key)
	assert.Equal(t, rotated.ID(), key.ID())

	// within idTokenKeyRetry an unknown kid doesn't read the files again
	again := rotateOnDisk(t, path, time.Now())
	key, err = IDTokenKey(again.ID())
	require.NoError(t, err)
	assert.Nil(t, key)
	idTokenKeys.forced = time.Now().Add(-idTokenKeyRetry)
	key, err = IDTokenKey(again.ID())
	require.NoError(t, err)
	assert.NotNil(t, key)
}
