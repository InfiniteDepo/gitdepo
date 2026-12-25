// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package storage_test

import (
	"io"
	"strings"
	"testing"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/storage/storagetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testTiers(t *testing.T, s storage.TieredStorage, tiers ...string) {
	for _, tier := range tiers {
		path := "tiered/" + tier
		n, err := s.SaveTier(path, strings.NewReader("data of "+tier), int64(len("data of "+tier)), tier)
		require.NoError(t, err)
		assert.EqualValues(t, len("data of "+tier), n)
		got, err := s.ObjectTier(path)
		require.NoError(t, err)
		assert.Equal(t, tier, got)
		if tier == "Archive" {
			continue // an archived blob can't be read before it is rehydrated
		}
		obj, err := s.Open(path)
		require.NoError(t, err)
		data, err := io.ReadAll(obj)
		require.NoError(t, err)
		require.NoError(t, obj.Close())
		assert.Equal(t, "data of "+tier, string(data))
	}
}

func TestMinioStorageClass(t *testing.T) {
	srv := storagetest.NewServer(t)
	s, err := storage.NewTieredStorage(srv.Storage("backups", "base/"))
	require.NoError(t, err)
	testTiers(t, s, "STANDARD", "STANDARD_IA", "GLACIER", "DEEP_ARCHIVE")
	assert.Equal(t, "GLACIER", srv.Object("backups", "base/tiered/GLACIER").StorageClass)

	// an untiered save keeps the bucket's default class
	_, err = s.Save("plain", strings.NewReader("x"), 1)
	require.NoError(t, err)
	got, err := s.ObjectTier("plain")
	require.NoError(t, err)
	assert.Equal(t, "STANDARD", got)
}

func TestAzureBlobAccessTier(t *testing.T) {
	s, err := storage.NewTieredStorage(storagetest.Azurite(t, "tiers", "base/"))
	require.NoError(t, err)
	testTiers(t, s, "Hot", "Cool", "Archive")
}

func TestTiers(t *testing.T) {
	assert.True(t, storage.ValidTier(setting.AzureBlobStorageType, "Archive"))
	assert.True(t, storage.ValidTier(setting.MinioStorageType, "DEEP_ARCHIVE"))
	assert.True(t, storage.ValidTier(setting.MinioStorageType, ""))
	assert.False(t, storage.ValidTier(setting.MinioStorageType, "Archive"))
	assert.False(t, storage.ValidTier(setting.LocalStorageType, "Hot"))
	assert.Equal(t, "Hot", storage.OnlineTier(setting.AzureBlobStorageType))
	assert.Equal(t, "STANDARD", storage.OnlineTier(setting.MinioStorageType))

	_, err := storage.NewTieredStorage(&setting.Storage{Type: setting.LocalStorageType, Path: t.TempDir()})
	require.ErrorContains(t, err, "no storage tiers")
}
