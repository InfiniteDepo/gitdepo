// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"forgejo.org/modules/gitpod"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The config file a Git pod writes, which git and the hooks can read, holds its settings but never a key.
func TestWriteGitPodConfig(t *testing.T) {
	file := filepath.Join(t.TempDir(), "conf", "app.ini")
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
	require.NoError(t, os.WriteFile(file, []byte("[old]\nSTALE = 1\n"), 0o600))
	key := "s3cr3t-share-key-of-at-least-32-chars"
	require.NoError(t, writeGitPodConfig(file, []string{
		"GITEA__GIT_PODS__MAIN_URL=http://main:3000/", "GITEA__SECURITY__INSTALL_LOCK=true", gitpod.ShareKeyEnv + "=" + key,
	}))
	content, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Contains(t, string(content), "MAIN_URL")
	assert.NotContains(t, string(content), "STALE", "written afresh")
	assert.NotContains(t, string(content), key)
	info, err := os.Stat(file)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	for _, v := range []string{"GITEA__GIT_PODS__SHARE_KEY=" + key, "GITEA__GIT_PODS__TOKEN_KEY=" + key} {
		require.Error(t, writeGitPodConfig(file, []string{v}), v)
	}
}
