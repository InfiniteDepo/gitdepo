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
	assert.Empty(t, s3.MinioConfig.BasePath)

	// a profile never reads [storage] or [storage.<type>], whatever they set
	require.NoError(t, load(`
[storage]
STORAGE_TYPE = azureblob
AZURE_BLOB_ENDPOINT = https://primary.blob.core.windows.net/
AZURE_BLOB_ACCOUNT_KEY = primary-key
MINIO_SECRET_ACCESS_KEY = primary-secret

[storage.azureblob]
AZURE_BLOB_ENDPOINT = https://typed.blob.core.windows.net/
AZURE_BLOB_ACCOUNT_NAME = typed
AZURE_BLOB_CONTAINER = gitea

[storage.minio]
MINIO_ENDPOINT = shared.example.com
MINIO_ACCESS_KEY_ID = shared-id
MINIO_USE_SSL = true

[backup.profile.offsite]
STORAGE_TYPE = azureblob
AZURE_BLOB_ENDPOINT = https://offsite.blob.core.windows.net/
AZURE_BLOB_CONTAINER = policies

[backup.profile.s3]
STORAGE_TYPE = minio
MINIO_ENDPOINT = own.example.com
MINIO_BUCKET = own-bucket
`))
	az = BackupProfiles["offsite"]
	assert.Equal(t, "https://offsite.blob.core.windows.net/", az.AzureBlobConfig.Endpoint)
	assert.Equal(t, "policies", az.AzureBlobConfig.Container)
	assert.Empty(t, az.AzureBlobConfig.AccountName)
	assert.Empty(t, az.AzureBlobConfig.AccountKey)
	s3 = BackupProfiles["s3"]
	assert.Equal(t, "own.example.com", s3.MinioConfig.Endpoint)
	assert.Equal(t, "own-bucket", s3.MinioConfig.Bucket)
	assert.Empty(t, s3.MinioConfig.AccessKeyID)
	assert.Empty(t, s3.MinioConfig.SecretAccessKey)
	assert.False(t, s3.MinioConfig.UseSSL)

	// the target must be named in the profile itself
	require.ErrorContains(t, load("[storage.minio]\nMINIO_ENDPOINT = shared.example.com\nMINIO_BUCKET = b\n[backup.profile.s3]\nSTORAGE_TYPE = minio\n"), "MINIO_ENDPOINT and MINIO_BUCKET are required")
	require.ErrorContains(t, load("[backup.profile.s3]\nSTORAGE_TYPE = minio\nMINIO_ENDPOINT = e\n"), "MINIO_ENDPOINT and MINIO_BUCKET are required")
	require.ErrorContains(t, load("[storage.azureblob]\nAZURE_BLOB_CONTAINER = gitea\n[backup.profile.az]\nSTORAGE_TYPE = azureblob\nAZURE_BLOB_ENDPOINT = https://x/\n"), "AZURE_BLOB_ENDPOINT and AZURE_BLOB_CONTAINER are required")

	require.NoError(t, load("[backups]\nENABLED = true\n"))
	assert.Empty(t, BackupProfiles)

	require.ErrorContains(t, load("[backup.profile.x]\nSTORAGE_TYPE = local\n"), "STORAGE_TYPE must be")
	require.ErrorContains(t, load("[backup.profile.x]\n"), "STORAGE_TYPE must be")
	require.ErrorContains(t, load("[backup.profile.Bad]\nSTORAGE_TYPE = minio\n"), "profile name")
	// keys of [backup] would be read by every profile
	require.ErrorContains(t, load("[backup]\nSTORAGE_TYPE = minio\n[backup.profile.x]\n"), "[backup] must have no keys")
	require.ErrorContains(t, load("[backup.profile]\nMINIO_SECRET_ACCESS_KEY = x\n[backup.profile.x]\nSTORAGE_TYPE = minio\n"), "[backup.profile] must have no keys")
}
