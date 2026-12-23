// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package util

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateFileExclusive(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "key")

	created, err := CreateFileExclusive(file, []byte("first"), 0o600)
	require.NoError(t, err)
	assert.True(t, created)
	content, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, "first", string(content))
	info, err := os.Stat(file)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	created, err = CreateFileExclusive(file, []byte("second"), 0o600)
	require.NoError(t, err)
	assert.False(t, created, "an existing file is kept")
	content, err = os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, "first", string(content))

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temporary file is left behind")
}

// Concurrent creators of one file: exactly one wins, and a reader never sees the file empty or half written.
func TestCreateFileExclusiveConcurrent(t *testing.T) {
	for range 10 {
		file := filepath.Join(t.TempDir(), "key")
		payloads := make([][]byte, 8)
		for i := range payloads {
			payloads[i] = bytes.Repeat([]byte{byte('a' + i)}, 1<<20)
		}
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
					content, err := os.ReadFile(file)
					if err != nil {
						continue
					}
					assert.Len(t, content, 1<<20, "a file that exists is whole")
				}
			})
		}
		var wins atomic.Int32
		errs := make([]error, len(payloads))
		var creators sync.WaitGroup
		for i, payload := range payloads {
			creators.Go(func() {
				var created bool
				created, errs[i] = CreateFileExclusive(file, payload, 0o600)
				if created {
					wins.Add(1)
				}
			})
		}
		creators.Wait()
		close(done)
		readers.Wait()

		for _, err := range errs {
			require.NoError(t, err)
		}

		assert.EqualValues(t, 1, wins.Load())
		content, err := os.ReadFile(file)
		require.NoError(t, err)
		assert.Contains(t, payloads, content)
	}
}
