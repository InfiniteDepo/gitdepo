// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package jwtx

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A rotated key keeps verifying the tokens it signed until it retires, and its file is removed after that.
func TestRotateAsymmetricKey(t *testing.T) {
	for _, alg := range []string{"RS256", "ES256", "EdDSA"} {
		t.Run(alg, func(t *testing.T) {
			keyPath := filepath.Join(t.TempDir(), "jwt", "private.pem")
			before, err := InitAsymmetricSigningKey(keyPath, alg)
			require.NoError(t, err)
			signed, err := before.JWT(jwt.MapClaims{"sub": "x"})
			require.NoError(t, err)

			now := time.Now()
			signFrom, retireAt := now.Add(time.Minute), now.Add(time.Hour)
			old, current, err := RotateAsymmetricKey(keyPath, alg, signFrom, retireAt)
			require.NoError(t, err)
			assert.Equal(t, before.ID(), old.ID())
			assert.NotEqual(t, before.ID(), current.ID())

			// the key file holds the new key, which signs from signFrom; loading it never creates another
			loaded, err := LoadRotatingSigningKey(keyPath, alg)
			require.NoError(t, err)
			assert.Equal(t, current.ID(), loaded.ID())
			assert.Equal(t, signFrom.Unix(), loaded.SignFrom.Unix())
			assert.True(t, loaded.SignUntil.IsZero())
			// the startup loader reads a key file with headers too
			started, err := InitAsymmetricSigningKey(keyPath, alg)
			require.NoError(t, err)
			assert.Equal(t, current.ID(), started.ID())

			previous, err := LoadPreviousSigningKeys(keyPath, now)
			require.NoError(t, err)
			require.Len(t, previous, 1)
			assert.Equal(t, before.ID(), previous[0].ID())
			assert.Equal(t, retireAt.Unix(), previous[0].RetireAt.Unix())
			assert.Equal(t, signFrom.Unix(), previous[0].SignUntil.Unix(), "the old key signs until the new one takes over")
			_, err = jwt.Parse(signed, func(*jwt.Token) (any, error) { return previous[0].VerifyKey(), nil })
			require.NoError(t, err, "a token signed before the rotation verifies with the previous key")
			_, err = jwt.Parse(signed, func(*jwt.Token) (any, error) { return current.VerifyKey(), nil })
			require.Error(t, err)

			// a second rotation keeps both earlier keys
			_, _, err = RotateAsymmetricKey(keyPath, alg, signFrom.Add(time.Minute), retireAt.Add(time.Minute))
			require.NoError(t, err)
			previous, err = LoadPreviousSigningKeys(keyPath, now)
			require.NoError(t, err)
			assert.Len(t, previous, 2)

			// at the retire time the first one is gone, file included
			previous, err = LoadPreviousSigningKeys(keyPath, retireAt)
			require.NoError(t, err)
			require.Len(t, previous, 1)
			assert.Equal(t, current.ID(), previous[0].ID())
			entries, err := os.ReadDir(filepath.Dir(keyPath))
			require.NoError(t, err)
			assert.Len(t, entries, 2, "the key file and one previous key, no temporary files")
		})
	}
}

func TestRotateAsymmetricKeyMissing(t *testing.T) {
	keyPath := filepath.Join(t.TempDir(), "private.pem")
	_, _, err := RotateAsymmetricKey(keyPath, "RS256", time.Now(), time.Now().Add(time.Hour))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, _, err = RotateAsymmetricKey(keyPath, "HS256", time.Now(), time.Now().Add(time.Hour))
	require.ErrorAs(t, err, &ErrInvalidAlgorithmType{})
}
