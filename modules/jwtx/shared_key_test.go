// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package jwtx

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"sync"
	"testing"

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

// An instance that reads the key while others create it finds no file or a whole key, never an empty or partial
// one, and the creation leaves no temporary files behind.
func TestLoadOrCreateAsymmetricKeyNeverPartial(t *testing.T) {
	for range 5 {
		dir := filepath.Join(t.TempDir(), "jwt")
		keyPath := filepath.Join(dir, "private.pem")
		done := make(chan struct{})
		var readers sync.WaitGroup
		for range 4 {
			readers.Go(func() {
				for {
					select {
					case <-done:
						return
					default:
					}
					if _, err := os.Stat(keyPath); err != nil {
						continue
					}
					_, err := loadPrivateKey(keyPath)
					assert.NoError(t, err, "a key file that exists is whole")
				}
			})
		}
		var creators sync.WaitGroup
		for range 8 {
			creators.Go(func() {
				_, err := loadOrCreateAsymmetricKey(keyPath, "RS256")
				assert.NoError(t, err)
			})
		}
		creators.Wait()
		close(done)
		readers.Wait()

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "private.pem", entries[0].Name())
	}
}
