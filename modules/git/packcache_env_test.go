// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPackCacheEnv(t *testing.T) {
	env := []string{"HOME=/h", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=a.b", "GIT_CONFIG_VALUE_0=c"}
	assert.Equal(t, env, PackCacheEnv(env), "the cache off changes nothing")

	defer test.MockVariableValue(&setting.GitCache.Enabled, true)()
	defer test.MockVariableValue(&setting.GitCache.Path, "/cache dir")()
	defer test.MockVariableValue(&setting.GitCache.MaxSize, int64(1000))()
	defer test.MockVariableValue(&setting.GitCache.MaxAge, time.Hour)()
	home := filepath.Join(t.TempDir(), "home dir")
	defer test.MockVariableValue(&setting.Git.HomePath, home)()
	assert.Equal(t, env, PackCacheEnv(env), "no hook before the server wrote its script")

	require.NoError(t, InitDelegateHooks(home))
	got := PackCacheEnv(env)
	assert.Equal(t, []string{
		"HOME=/h", "GIT_CONFIG_KEY_0=a.b", "GIT_CONFIG_VALUE_0=c",
		"GIT_CONFIG_KEY_1=uploadpack.packObjectsHook",
		`GIT_CONFIG_VALUE_1="` + home + `/hooks/pack-objects-hook" --dir="/cache dir" --max-size=1000 --max-age=1h0m0s --git=` + GitExecutable + ` --`,
		"GIT_CONFIG_COUNT=2",
	}, got)
}

func TestPackObjectsHookScript(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, InitDelegateHooks(home))
	script := filepath.Join(home, "hooks", packObjectsHookScript)
	content, err := os.ReadFile(script)
	require.NoError(t, err)
	assert.Contains(t, string(content), "\n"+hookEnv+" exec "+hookBinaryPath()+` hook pack-objects "$@"`+"\n")
	fi, err := os.Stat(script)
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode().Perm()&0o100, "executable")
}
