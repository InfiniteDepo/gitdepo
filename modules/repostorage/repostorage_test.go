// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repostorage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidLocation(t *testing.T) {
	for _, share := range []string{"", "p-1", "o-12-direct", "u-3"} {
		assert.True(t, ValidShare(share), share)
	}
	for _, share := range []string{"P-1", "-p", "p/1", "..", ".shares", "p_1", strings.Repeat("a", 64)} {
		assert.False(t, ValidShare(share), share)
	}
	for _, folder := range []string{"5.git", "user2/repo1.git", "org3/project/repo.git"} {
		assert.True(t, ValidFolder(folder), folder)
	}
	for _, folder := range []string{"", "5", "/5.git", "../5.git", "a/../5.git", "./5.git", ".git", `a\5.git`, "a//5.git", ".shares/p-1/5.git"} {
		assert.False(t, ValidFolder(folder), folder)
	}
}

func TestPath(t *testing.T) {
	root := t.TempDir()
	defer test.MockVariableValue(&setting.RepoRootPath, root)()
	defer test.MockVariableValue(&setting.RepoStorage.SharesRoot, "")()

	assert.Equal(t, filepath.Join(root, "user2", "repo1.git"), Path(LegacyShare, "user2/repo1.git"))
	assert.Equal(t, filepath.Join(root, ".shares", "p-4", "7.git"), Path("p-4", "7.git"))
	assert.Equal(t, filepath.Join(root, ".shares", "p-4", "7.wiki.git"), WikiPath(Path("p-4", "7.git")))

	shares := t.TempDir()
	defer test.MockVariableValue(&setting.RepoStorage.SharesRoot, shares)()
	assert.Equal(t, filepath.Join(shares, "u-2", "9.git"), Path("u-2", "9.git"))

	p, err := CheckedPath("u-2", "9.git")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(shares, "u-2", "9.git"), p)
	_, err = CheckedPath("u-2", "../../etc.git")
	require.Error(t, err)
	_, err = CheckedPath("../x", "9.git")
	require.Error(t, err)
}

func TestLocalProvider(t *testing.T) {
	defer test.MockVariableValue(&setting.RepoRootPath, t.TempDir())()
	defer test.MockVariableValue(&setting.RepoStorage.SharesRoot, "")()
	p := GetProvider()

	size, err := p.Usage(t.Context(), "p-1")
	require.NoError(t, err)
	assert.Zero(t, size, "a share that doesn't exist yet")

	require.NoError(t, p.CreateShare(t.Context(), "p-1"))
	require.NoError(t, p.CreateShare(t.Context(), "p-1"), "creating it again")
	assert.DirExists(t, p.SharePath("p-1"))
	require.Error(t, p.CreateShare(t.Context(), LegacyShare))
	require.Error(t, p.CreateShare(t.Context(), "../p-1"))

	require.NoError(t, os.MkdirAll(filepath.Join(p.SharePath("p-1"), "3.git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(p.SharePath("p-1"), "3.git", "HEAD"), []byte("12345"), 0o644))
	size, err = p.Usage(t.Context(), "p-1")
	require.NoError(t, err)
	assert.EqualValues(t, 5, size)
}
