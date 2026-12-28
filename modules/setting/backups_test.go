// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadBackupsAzureBlob(t *testing.T) {
	old := Backups
	t.Cleanup(func() { Backups = old })

	cfg, err := NewConfigProviderFromData(`
[backups]
ENABLED = true

[storage.backups]
STORAGE_TYPE = azureblob
AZURE_BLOB_ENDPOINT = https://account.blob.core.windows.net/
AZURE_BLOB_ACCOUNT_NAME = account
AZURE_BLOB_CONTAINER = backups-container
`)
	require.NoError(t, err)
	require.NoError(t, loadBackupsFrom(cfg))

	assert.True(t, Backups.Enabled)
	assert.EqualValues(t, "azureblob", Backups.Storage.Type)
	assert.Equal(t, "https://account.blob.core.windows.net/", Backups.Storage.AzureBlobConfig.Endpoint)
	assert.Equal(t, "account", Backups.Storage.AzureBlobConfig.AccountName)
	assert.Equal(t, "backups-container", Backups.Storage.AzureBlobConfig.Container)
}

func TestLoadOffClusterBackups(t *testing.T) {
	oldBackups := Backups
	t.Cleanup(func() { Backups = oldBackups })

	load := func(ini string) error {
		Backups = oldBackups
		cfg, err := NewConfigProviderFromData(ini)
		require.NoError(t, err)
		return loadBackupsFrom(cfg)
	}
	const local = "[backups]\nENABLED = true\n[storage.backups]\nSTORAGE_TYPE = azureblob\nAZURE_BLOB_ENDPOINT = https://local.blob.core.windows.net/\n"
	const offcluster = "[backups_offcluster]\nENABLED = true\n[storage.backups_offcluster]\nSTORAGE_TYPE = azureblob\nAZURE_BLOB_ENDPOINT = https://offsite.blob.core.windows.net/\nAZURE_BLOB_CONTAINER = bundles\n"

	require.NoError(t, load(local))
	assert.False(t, Backups.OffCluster.Enabled)
	require.NoError(t, load(local+strings.Replace(offcluster, "ENABLED = true\n", "", 1)))
	assert.False(t, Backups.OffCluster.Enabled, "off unless its own section turns it on")

	require.NoError(t, load(local+offcluster))
	assert.True(t, Backups.OffCluster.Enabled)
	assert.False(t, Backups.OffCluster.AllowMutable)
	assert.Equal(t, 13, Backups.OffCluster.RetentionWeeks)
	assert.Equal(t, "https://offsite.blob.core.windows.net/", Backups.OffCluster.Storage.AzureBlobConfig.Endpoint)
	assert.Equal(t, "bundles", Backups.OffCluster.Storage.AzureBlobConfig.Container)

	for name, tc := range map[string]struct{ ini, err string }{
		"backups off":        {offcluster, "needs [backups] ENABLED"},
		"not azure blob":     {local + "[backups_offcluster]\nENABLED = true\n[storage.backups_offcluster]\nSTORAGE_TYPE = minio\n", "must be azureblob"},
		"account key":        {local + offcluster + "AZURE_BLOB_ACCOUNT_KEY = a-key\n", "must not use AZURE_BLOB_ACCOUNT_KEY"},
		"inherited key":      {"[storage]\nAZURE_BLOB_ACCOUNT_KEY = a-key\n" + local + offcluster, "must not use AZURE_BLOB_ACCOUNT_KEY"},
		"SAS token":          {local + strings.Replace(offcluster, "windows.net/", "windows.net/?sv=1&sig=x", 1), "must not carry a query"},
		"same account":       {local + strings.Replace(offcluster, "offsite", "local", 1), "another storage account"},
		"same account, port": {local + strings.Replace(offcluster, "offsite.blob.core.windows.net/", "LOCAL.blob.core.windows.net:443", 1), "another storage account"},
		"too short to keep":  {local + offcluster[:len("[backups_offcluster]\nENABLED = true\n")] + "RETENTION_WEEKS = 0\n" + offcluster[len("[backups_offcluster]\nENABLED = true\n"):], "at least 1"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.ErrorContains(t, load(tc.ini), tc.err)
		})
	}
}

func TestLoadProjectSnapshots(t *testing.T) {
	old := Backups
	t.Cleanup(func() { Backups = old })
	load := func(ini string) error {
		Backups = old
		cfg, err := NewConfigProviderFromData("[backups]\n" + ini)
		require.NoError(t, err)
		return loadBackupsFrom(cfg)
	}
	require.NoError(t, load(""))
	assert.False(t, Backups.ProjectSnapshots, "off by default: snapshots are billed")
	assert.Equal(t, 14, Backups.ProjectSnapshotRetentionDays)

	require.NoError(t, load("PROJECT_SNAPSHOTS = true\nPROJECT_SNAPSHOT_INTERVAL = 6h\nPROJECT_SNAPSHOT_RETENTION_DAYS = 30\n"))
	assert.True(t, Backups.ProjectSnapshots)
	assert.Equal(t, 6*time.Hour, Backups.ProjectSnapshotInterval)

	require.ErrorContains(t, load("PROJECT_SNAPSHOT_INTERVAL = 1h\nPROJECT_SNAPSHOT_RETENTION_DAYS = 8\n"), "keeps 192 snapshots per project")
	require.ErrorContains(t, load("PROJECT_SNAPSHOT_INTERVAL = 10m\n"), "an hour or more")
	require.ErrorContains(t, load("PROJECT_SNAPSHOT_RETENTION_DAYS = 0\n"), "an hour or more")

	require.NoError(t, load(""))
	assert.Zero(t, Backups.ProjectSnapshotWritePause, "crash-consistent by default")
	assert.Equal(t, 30*time.Second, Backups.ProjectSnapshotWritePauseMaxHold)
	require.NoError(t, load("PROJECT_SNAPSHOT_WRITE_PAUSE = 5s\nPROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD = 40s\n"))
	assert.Equal(t, 5*time.Second, Backups.ProjectSnapshotWritePause)
	assert.Equal(t, 40*time.Second, Backups.ProjectSnapshotWritePauseMaxHold)
	require.ErrorContains(t, load("PROJECT_SNAPSHOT_WRITE_PAUSE = 30s\nPROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD = 30s\n"), "shorter than [repository] STORAGE_MOVE_LOCK_TIMEOUT")
	require.NoError(t, load("PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD = 5m\n"), "only a pausing schedule is checked at start")
	for _, bad := range []string{"PROJECT_SNAPSHOT_WRITE_PAUSE = -1s", "PROJECT_SNAPSHOT_WRITE_PAUSE = 2m", "PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD = 0", "PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD = 6m"} {
		require.ErrorContains(t, load(bad+"\n"), "PROJECT_SNAPSHOT_WRITE_PAUSE", bad)
	}
}
