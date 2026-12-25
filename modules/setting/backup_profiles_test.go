// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"testing"

	"forgejo.org/modules/test"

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

// A profile must not be the storage the instance itself uses: a backup next to its source is none.
func TestBackupProfileInstanceStorage(t *testing.T) {
	oldProfiles, oldAttachment, oldLFS, oldBackups := BackupProfiles, Attachment, LFS, Backups
	t.Cleanup(func() { BackupProfiles, Attachment, LFS, Backups = oldProfiles, oldAttachment, oldLFS, oldBackups })
	check := func(ini string) error {
		Backups = oldBackups
		cfg, err := NewConfigProviderFromData(ini)
		require.NoError(t, err)
		require.NoError(t, loadAttachmentFrom(cfg))
		require.NoError(t, loadLFSFrom(cfg))
		require.NoError(t, loadBackupsFrom(cfg))
		return checkBackupProfiles()
	}
	const azure = "[storage]\nSTORAGE_TYPE = azureblob\nAZURE_BLOB_ENDPOINT = https://primary.blob.core.windows.net\nAZURE_BLOB_CONTAINER = gitdepo\n"
	const minio = "[storage.minio]\nSTORAGE_TYPE = minio\nMINIO_ENDPOINT = s3.example.com\nMINIO_USE_SSL = true\n[lfs]\nSTORAGE_TYPE = minio\nMINIO_BUCKET = lfs\n"
	const bundles = "[backups]\nENABLED = true\n[storage.backups]\nSTORAGE_TYPE = minio\nMINIO_ENDPOINT = bundles.example.com:9000\nMINIO_BUCKET = bundles\n"
	azureProfile := func(endpoint, container string) string {
		return "[backup.profile.p]\nSTORAGE_TYPE = azureblob\nAZURE_BLOB_ENDPOINT = " + endpoint + "\nAZURE_BLOB_CONTAINER = " + container + "\n"
	}
	minioProfile := func(endpoint, bucket, more string) string {
		return "[backup.profile.p]\nSTORAGE_TYPE = minio\nMINIO_ENDPOINT = " + endpoint + "\nMINIO_BUCKET = " + bucket + "\n" + more
	}
	for name, tc := range map[string]struct{ ini, section string }{
		"[storage]":              {azure + azureProfile("https://primary.blob.core.windows.net", "gitdepo"), "attachment"},
		"port, case, base path":  {azure + azureProfile("https://PRIMARY.blob.core.windows.net:443/", "gitdepo") + "AZURE_BLOB_BASE_PATH = backups/\n", "attachment"},
		"[storage.minio]":        {minio + minioProfile("S3.example.com:443", "lfs", "MINIO_USE_SSL = true\n"), "lfs"},
		"[backups]":              {bundles + minioProfile("bundles.example.com:9000", "bundles", ""), "backups"},
		"other container":        {azure + azureProfile("https://primary.blob.core.windows.net", "offsite"), ""},
		"other account":          {azure + azureProfile("https://offsite.blob.core.windows.net", "gitdepo"), ""},
		"other bucket":           {minio + minioProfile("s3.example.com", "backups", "MINIO_USE_SSL = true\n"), ""},
		"other port":             {minio + minioProfile("s3.example.com:9000", "lfs", "MINIO_USE_SSL = true\n"), ""},
		"plain http, other port": {minio + minioProfile("s3.example.com", "lfs", ""), ""},
		"other storage type":     {azure + minioProfile("primary.blob.core.windows.net", "gitdepo", "MINIO_USE_SSL = true\n"), ""},
		"local storage":          {minioProfile("localhost:9000", "gitea", ""), ""},
	} {
		t.Run(name, func(t *testing.T) {
			err := check(tc.ini)
			if tc.section == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "[backup.profile.p] is the storage of ["+tc.section+"]")
		})
	}
}

// instanceStorages lists the storages of the instance by the section the check names them with.
func instanceStorages() map[string]**Storage {
	return map[string]**Storage{
		"attachment":          &Attachment.Storage,
		"lfs":                 &LFS.Storage,
		"avatar":              &Avatar.Storage,
		"repo-avatar":         &RepoAvatar.Storage,
		"repo-archive":        &RepoArchive.Storage,
		"packages":            &Packages.Storage,
		"storage.actions_log": &Actions.LogStorage,
		"actions.artifacts":   &Actions.ArtifactStorage,
		"backups":             &Backups.Storage,
		"backups_offcluster":  &Backups.OffCluster.Storage,
	}
}

// Every storage of the instance is checked: a profile on any of them is refused, and names its section.
func TestBackupProfileEveryInstanceStorage(t *testing.T) {
	storages := instanceStorages()
	for _, s := range storages {
		defer test.MockVariableValue(s, nil)()
	}
	own := func(bucket string) *Storage {
		return &Storage{Type: MinioStorageType, MinioConfig: MinioStorageConfig{Endpoint: "s3.example.com", Bucket: bucket, UseSSL: true}}
	}
	defer test.MockVariableValue(&BackupProfiles, map[string]*Storage{"p": own("shared")})()
	require.NoError(t, checkBackupProfiles())
	for section, s := range storages {
		t.Run(section, func(t *testing.T) {
			for other, o := range storages {
				*o = own("bucket-of-" + other)
			}
			require.NoError(t, checkBackupProfiles())
			*s = own("shared")
			assert.Equal(t, section, BackupProfileInstanceStorage(BackupProfiles["p"]))
			require.ErrorContains(t, checkBackupProfiles(), "[backup.profile.p] is the storage of ["+section+"]")
		})
	}
}

// The check is part of loading the settings: an instance with such a profile doesn't start.
func TestBackupProfileCheckedOnLoad(t *testing.T) {
	// loading rewrites the instance's storages: later tests of the package must find them as they were
	for section, s := range instanceStorages() {
		before := *s
		t.Cleanup(func() { assert.Same(t, before, *s, section) })
	}
	defer test.MockVariableValue(&BackupProfiles, BackupProfiles)()
	defer test.MockVariableValue(&Backups, Backups)()
	defer test.MockVariableValue(&Attachment, Attachment)()
	defer test.MockVariableValue(&LFS, LFS)()
	defer test.MockVariableValue(&Avatar, Avatar)()
	defer test.MockVariableValue(&RepoAvatar, RepoAvatar)()
	defer test.MockVariableValue(&RepoArchive, RepoArchive)()
	defer test.MockVariableValue(&Packages, Packages)()
	defer test.MockVariableValue(&Actions, Actions)()
	load := func(container string) error {
		cfg, err := NewConfigProviderFromData(`
[storage]
STORAGE_TYPE = azureblob
AZURE_BLOB_ENDPOINT = https://primary.blob.core.windows.net
AZURE_BLOB_CONTAINER = gitdepo

[backups]
ENABLED = true

[backup.profile.p]
STORAGE_TYPE = azureblob
AZURE_BLOB_ENDPOINT = https://PRIMARY.blob.core.windows.net:443/
AZURE_BLOB_CONTAINER = ` + container + "\n")
		require.NoError(t, err)
		return loadCommonSettingsFrom(cfg)
	}
	require.NoError(t, load("offsite"))
	require.Contains(t, BackupProfiles, "p")
	require.ErrorContains(t, load("gitdepo"), "[backup.profile.p] is the storage of [")
}
