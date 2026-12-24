// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"testing"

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
