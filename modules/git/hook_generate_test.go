// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"os"
	"path/filepath"
	"testing"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInitDelegateHooks(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "hooks", "update.d", "gitea")
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o755))
	require.NoError(t, os.WriteFile(stale, []byte("#!/bin/sh\n"), 0o755))

	require.NoError(t, InitDelegateHooks(dir))

	for _, name := range []string{"pre-receive", "update", "post-receive", "proc-receive"} {
		assert.FileExists(t, filepath.Join(dir, "hooks", name))
	}
	assert.FileExists(t, filepath.Join(dir, "hooks", "pre-receive.d", "gitea"))
	assert.FileExists(t, filepath.Join(dir, "hooks", "post-receive.d", "gitea"))
	for _, path := range []string{"pre-receive.d/gitea", "post-receive.d/gitea", "proc-receive"} {
		content, err := os.ReadFile(filepath.Join(dir, "hooks", path))
		require.NoError(t, err)
		assert.Contains(t, string(content), "\n"+hookEnv+" ", path)
	}
	// the update hook of the binary does nothing, so a push doesn't start it (and an old one is removed)
	assert.NoFileExists(t, stale)
	assert.DirExists(t, filepath.Join(dir, "hooks", "update.d"))
}

func TestHookBinaryPath(t *testing.T) {
	dir := t.TempDir()
	defer test.MockVariableValue(&setting.AppPath, filepath.Join(dir, "gitdepo"))()
	defer test.MockVariableValue(&setting.AppVer, "1.2.3")()
	hook := filepath.Join(dir, "gitdepo-hook")
	writeHook := func(t *testing.T, path, version string, mode os.FileMode) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho \"gitdepo-hook version "+version+"\"\n"), mode))
		require.NoError(t, os.Chmod(path, mode))
	}

	// without the lean hook binary, the main binary runs the hooks
	assert.Equal(t, setting.AppPath, hookBinaryPath())
	require.NoError(t, os.Mkdir(hook, 0o755))
	assert.Equal(t, setting.AppPath, hookBinaryPath(), "a directory is no binary")
	require.NoError(t, os.Remove(hook))

	writeHook(t, hook, "1.2.2", 0o755)
	assert.Equal(t, setting.AppPath, hookBinaryPath(), "a hook binary of another build")
	writeHook(t, hook, "1.2.3", 0o644)
	assert.Equal(t, setting.AppPath, hookBinaryPath(), "a file that can't run")
	require.NoError(t, os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755))
	assert.Equal(t, setting.AppPath, hookBinaryPath(), "a hook binary that fails")

	writeHook(t, hook, "1.2.3", 0o755)
	assert.Equal(t, hook, hookBinaryPath())

	hooks := t.TempDir()
	require.NoError(t, InitDelegateHooks(hooks))
	for _, path := range []string{"pre-receive.d/gitea", "post-receive.d/gitea", "proc-receive"} {
		content, err := os.ReadFile(filepath.Join(hooks, "hooks", path))
		require.NoError(t, err)
		assert.Contains(t, string(content), " "+hook+" hook --config=", path)
	}

	// Windows: gitdepo.exe -> gitdepo-hook.exe
	setting.AppPath = filepath.Join(dir, "gitdepo.exe")
	assert.Equal(t, setting.AppPath, hookBinaryPath())
	writeHook(t, filepath.Join(dir, "gitdepo-hook.exe"), "1.2.3", 0o755)
	assert.Equal(t, filepath.Join(dir, "gitdepo-hook.exe"), hookBinaryPath())
}
