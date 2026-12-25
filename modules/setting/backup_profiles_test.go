// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadBackupProfiles(t *testing.T) {
	old := BackupProfiles
	t.Cleanup(func() { BackupProfiles = old })
	load := func(ini string) error {
		cfg, err := NewConfigProviderFromData(ini)
		require.NoError(t, err)
		return loadBackupProfilesFrom(cfg)
	}

	require.NoError(t, load(`
[backups]
ENABLED = true
STORAGE_TYPE = local

[backup.profile.offsite]
STORAGE_TYPE = azureblob
AZURE_BLOB_ENDPOINT = https://offsite.blob.core.windows.net/
AZURE_BLOB_CONTAINER = policies
AZURE_BLOB_BASE_PATH = gitdepo/

[backup.profile.s3]
STORAGE_TYPE = minio
MINIO_ENDPOINT = s3.example.com
MINIO_BUCKET = backups
MINIO_SECRET_ACCESS_KEY = secret
`))
	require.Len(t, BackupProfiles, 2)
	az := BackupProfiles["offsite"]
	assert.Equal(t, AzureBlobStorageType, az.Type)
	assert.Equal(t, "https://offsite.blob.core.windows.net/", az.AzureBlobConfig.Endpoint)
	assert.Equal(t, "policies", az.AzureBlobConfig.Container)
	assert.Equal(t, "gitdepo/", az.AzureBlobConfig.BasePath)
	assert.Empty(t, az.AzureBlobConfig.AccountKey)
	s3 := BackupProfiles["s3"]
	assert.Equal(t, MinioStorageType, s3.Type)
	assert.Equal(t, "s3.example.com", s3.MinioConfig.Endpoint)
	assert.Equal(t, "backups", s3.MinioConfig.Bucket)
	assert.Equal(t, "secret", s3.MinioConfig.SecretAccessKey)
	assert.Equal(t, "backup_profile_s3/", s3.MinioConfig.BasePath)

	// credentials of a [storage.<type>] section, as every other storage reads them
	require.NoError(t, load(`
[storage.minio]
MINIO_ENDPOINT = shared.example.com
MINIO_ACCESS_KEY_ID = shared-id

[backup.profile.s3]
STORAGE_TYPE = minio
MINIO_BUCKET = own-bucket
`))
	assert.Equal(t, "shared.example.com", BackupProfiles["s3"].MinioConfig.Endpoint)
	assert.Equal(t, "shared-id", BackupProfiles["s3"].MinioConfig.AccessKeyID)
	assert.Equal(t, "own-bucket", BackupProfiles["s3"].MinioConfig.Bucket)

	require.NoError(t, load("[backups]\nENABLED = true\n"))
	assert.Empty(t, BackupProfiles)

	require.ErrorContains(t, load("[backup.profile.x]\nSTORAGE_TYPE = local\n"), "STORAGE_TYPE must be")
	require.ErrorContains(t, load("[backup.profile.x]\n"), "STORAGE_TYPE must be")
	require.ErrorContains(t, load("[backup.profile.Bad]\nSTORAGE_TYPE = minio\n"), "profile name")
	// keys of [backup] would be read by every profile
	require.ErrorContains(t, load("[backup]\nSTORAGE_TYPE = minio\n[backup.profile.x]\n"), "[backup] must have no keys")
	require.ErrorContains(t, load("[backup.profile]\nMINIO_SECRET_ACCESS_KEY = x\n[backup.profile.x]\nSTORAGE_TYPE = minio\n"), "[backup.profile] must have no keys")
}
