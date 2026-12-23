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

	cfg, err = NewConfigProviderFromData(`
[repository]
ROOT = /data/repos
STORAGE_LAYOUT = by-id
STORAGE_SHARES_ROOT = shares
`)
	require.NoError(t, err)
	loadRepositoryFrom(cfg)
	assert.Equal(t, RepoStorageByID, RepoStorage.Layout)
	assert.Equal(t, filepath.Join(AppWorkPath, "shares"), RepoSharesRoot())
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
