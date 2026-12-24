// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadRepoStorage(t *testing.T) {
	saved, savedRoot := RepoStorage, RepoRootPath
	t.Cleanup(func() { RepoStorage, RepoRootPath = saved, savedRoot })

	cfg, err := NewConfigProviderFromData(`
[repository]
ROOT = /data/repos
`)
	require.NoError(t, err)
	loadRepositoryFrom(cfg)
	assert.Equal(t, RepoStorageLegacy, RepoStorage.Layout)
	assert.Equal(t, "local", RepoStorage.Provider)
	assert.Equal(t, filepath.Join(RepoRootPath, ".shares"), RepoSharesRoot())
	assert.Equal(t, 2, RepoStorage.ProjectMoveConcurrency)
	assert.Zero(t, RepoStorage.ProjectMoveBandwidth)

	cfg, err = NewConfigProviderFromData(`
[repository]
ROOT = /data/repos
STORAGE_LAYOUT = by-id
STORAGE_SHARES_ROOT = shares
STORAGE_PROJECT_MOVE_CONCURRENCY = 5
STORAGE_PROJECT_MOVE_BANDWIDTH = 50MB
`)
	require.NoError(t, err)
	loadRepositoryFrom(cfg)
	assert.Equal(t, RepoStorageByID, RepoStorage.Layout)
	assert.Equal(t, filepath.Join(AppWorkPath, "shares"), RepoSharesRoot())
	assert.Equal(t, 5, RepoStorage.ProjectMoveConcurrency)
	assert.EqualValues(t, 50_000_000, RepoStorage.ProjectMoveBandwidth)
}

func TestCheckSharesRoot(t *testing.T) {
	root := filepath.FromSlash("/data/repos")
	for shares, ok := range map[string]bool{
		"/data/shares":            true,
		"/data/repos/.shares":     true,
		"/data/repos/.x/y":        true,
		"/data/repos..x":          true,
		"/data/repos/..x":         true,
		"/data/repos":             false,
		"/data/repos/shares":      false,
		"/data/repos/user2":       false,
		"/data/repos/user2/.deep": false,
	} {
		err := checkSharesRoot(filepath.FromSlash(shares), root)
		if ok {
			assert.NoError(t, err, shares)
		} else {
			assert.Error(t, err, shares)
		}
	}
}

func TestLoadRepoStorageAzure(t *testing.T) {
	load := func(t *testing.T, ini string) (RepoStorageAzureConfig, error) {
		cfg, err := NewConfigProviderFromData(ini)
		require.NoError(t, err)
		return loadRepoStorageAzure(cfg.Section("repository.azure"))
	}
	const base = `[repository.azure]
SUBSCRIPTION_ID = 00000000-0000-0000-0000-000000000000
RESOURCE_GROUP = gitdepo
LOCATION = eastus2
PRIVATE_ENDPOINT_SUBNET_ID = /subscriptions/s/resourceGroups/net/providers/Microsoft.Network/virtualNetworks/v/subnets/pe
PRIVATE_DNS_ZONE_ID = /subscriptions/s/resourceGroups/net/providers/Microsoft.Network/privateDnsZones/privatelink.file.core.windows.net
`
	c, err := load(t, base+"INSTALL_ID = prod\n")
	require.NoError(t, err)
	assert.True(t, c.AccountPerOrg)
	assert.Equal(t, 250, c.AccountLimit)
	assert.Equal(t, "Premium_ZRS", c.SKU)
	assert.EqualValues(t, 100, c.ShareQuotaGiB)

	c, err = load(t, `[repository.azure]
SUBSCRIPTION_ID = s
RESOURCE_GROUP = gitdepo
LOCATION = eastus2
INSTALL_ID = t
ACCOUNT_PER_ORG = false
POOL_ACCOUNTS = gdpoola, gdpoolb
`)
	require.NoError(t, err)
	assert.Equal(t, []string{"gdpoola", "gdpoolb"}, c.PoolAccounts)

	for name, ini := range map[string]string{
		"no install id":                          base,
		"install id with digit":                  base + "INSTALL_ID = prod1\n",
		"install id too long":                    base + "INSTALL_ID = abcdefghijk\n",
		"install id uppercase":                   base + "INSTALL_ID = Prod\n",
		"standard sku":                           base + "INSTALL_ID = p\nSKU = Standard_LRS\n",
		"small share":                            base + "INSTALL_ID = p\nSHARE_QUOTA_GIB = 10\n",
		"premium v2 minimum":                     base + "INSTALL_ID = p\nSHARE_QUOTA_GIB = 32\n",
		"below the v1 minimum":                   base + "INSTALL_ID = p\nSKU = Premium_LRS\nSHARE_QUOTA_GIB = 99\n",
		"zero limit":                             base + "INSTALL_ID = p\nACCOUNT_LIMIT = 0\n",
		"no subnet":                              "[repository.azure]\nSUBSCRIPTION_ID = s\nRESOURCE_GROUP = g\nLOCATION = l\nINSTALL_ID = p\n",
		"no pool":                                base + "INSTALL_ID = p\nACCOUNT_PER_ORG = false\n",
		"invalid pool name":                      base + "INSTALL_ID = p\nACCOUNT_PER_ORG = false\nPOOL_ACCOUNTS = Pool_A\n",
		"invalid pool name with ACCOUNT_PER_ORG": base + "INSTALL_ID = p\nPOOL_ACCOUNTS = Pool_A\n",
		"no resource group":                      "[repository.azure]\nSUBSCRIPTION_ID = s\nLOCATION = l\nINSTALL_ID = p\n",
		"negative poll interval":                 base + "INSTALL_ID = p\nPOLL_INTERVAL = -1s\n",
		"short poll interval":                    base + "INSTALL_ID = p\nPOLL_INTERVAL = 100ms\n",
	} {
		_, err := load(t, ini)
		assert.Error(t, err, name)
	}
}
