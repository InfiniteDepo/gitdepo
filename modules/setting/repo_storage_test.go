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
