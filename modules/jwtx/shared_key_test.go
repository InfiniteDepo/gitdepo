// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package jwtx

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Instances that share a data directory and start at once all use the one key the first of them wrote.
func TestLoadOrCreateAsymmetricKeyShared(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "jwt", "private.pem")
	keys := make([][]byte, 8)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Go(func() {
			key, err := loadOrCreateAsymmetricKey(keyPath, "RS256")
			if assert.NoError(t, err) {
				keys[i], err = x509.MarshalPKCS8PrivateKey(key)
				assert.NoError(t, err)
			}
		})
	}
	wg.Wait()
	onDisk, err := loadPrivateKey(keyPath)
	require.NoError(t, err)
	want, err := x509.MarshalPKCS8PrivateKey(onDisk)
	require.NoError(t, err)
	for _, key := range keys {
		assert.Equal(t, want, key)
	}
}

// An instance that finds the file another one has only just created waits until it is written.
func TestLoadNewKeyWaitsForWriter(t *testing.T) {
	dir := t.TempDir()
	written := filepath.Join(dir, "written.pem")
	require.NoError(t, createAsymmetricKey(written, "ES256"))
	content, err := os.ReadFile(written)
	require.NoError(t, err)

	keyPath := filepath.Join(dir, "private.pem")
	require.NoError(t, os.WriteFile(keyPath, nil, 0o600)) // created, not written yet
	go func() {
		time.Sleep(200 * time.Millisecond)
		assert.NoError(t, os.WriteFile(keyPath, content, 0o600))
	}()
	require.NoError(t, createAsymmetricKey(keyPath, "ES256"), "an existing file is left alone")
	key, err := LoadNewKey(func() (any, error) { return loadPrivateKey(keyPath) })
	require.NoError(t, err)
	assert.NotNil(t, key)

	defer func(old time.Duration) { NewKeyWait = old }(NewKeyWait)
	NewKeyWait = 100 * time.Millisecond
	require.NoError(t, os.WriteFile(keyPath, []byte("garbage"), 0o600))
	_, err = LoadNewKey(func() (any, error) { return loadPrivateKey(keyPath) })
	assert.Error(t, err, "a file that never becomes a key is an error after the wait")
}
