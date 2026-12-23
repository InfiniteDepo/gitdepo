// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testRun(m *testing.M) error {
	gitHomePath, err := os.MkdirTemp(os.TempDir(), "git-home")
	if err != nil {
		return fmt.Errorf("unable to create temp dir: %w", err)
	}
	defer util.RemoveAll(gitHomePath)
	setting.Git.HomePath = gitHomePath

	if err = InitFull(context.Background()); err != nil {
		return fmt.Errorf("failed to call Init: %w", err)
	}

	exitCode := m.Run()
	if exitCode != 0 {
		return fmt.Errorf("run test failed, ExitCode=%d", exitCode)
	}
	return nil
}

func TestMain(m *testing.M) {
	if err := testRun(m); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Test failed: %v", err)
		os.Exit(1)
	}
}

func gitConfigContains(sub string) bool {
	if b, err := os.ReadFile(HomeDir() + "/.gitconfig"); err == nil {
		return strings.Contains(string(b), sub)
	}
	return false
}

func TestGitConfig(t *testing.T) {
	assert.False(t, gitConfigContains("key-a"))

	require.NoError(t, configSetNonExist("test.key-a", "val-a"))
	assert.True(t, gitConfigContains("key-a = val-a"))

	require.NoError(t, configSetNonExist("test.key-a", "val-a-changed"))
	assert.False(t, gitConfigContains("key-a = val-a-changed"))

	require.NoError(t, configSet("test.key-a", "val-a-changed"))
	assert.True(t, gitConfigContains("key-a = val-a-changed"))

	require.NoError(t, configAddNonExist("test.key-b", "val-b"))
	assert.True(t, gitConfigContains("key-b = val-b"))

	require.NoError(t, configAddNonExist("test.key-b", "val-2b"))
	assert.True(t, gitConfigContains("key-b = val-b"))
	assert.True(t, gitConfigContains("key-b = val-2b"))

	require.NoError(t, configUnsetAll("test.key-b", "val-b"))
	assert.False(t, gitConfigContains("key-b = val-b"))
	assert.True(t, gitConfigContains("key-b = val-2b"))

	require.NoError(t, configUnsetAll("test.key-b", "val-2b"))
	assert.False(t, gitConfigContains("key-b = val-2b"))

	require.NoError(t, configSet("test.key-x", "*"))
	assert.True(t, gitConfigContains("key-x = *"))
	require.NoError(t, configSetNonExist("test.key-x", "*"))
	require.NoError(t, configUnsetAll("test.key-x", "*"))
	assert.False(t, gitConfigContains("key-x = *"))
}

// Instances sharing the git home write the global config at the same time when they start: a write waits for
// another process's lock instead of failing the start.
func TestGitConfigWaitsForLock(t *testing.T) {
	lock := filepath.Join(HomeDir(), ".gitconfig.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	time.AfterFunc(200*time.Millisecond, func() { _ = os.Remove(lock) })
	require.NoError(t, configSet("test.key-lock", "after"))
	assert.True(t, gitConfigContains("key-lock = after"))
	require.NoError(t, configUnsetAll("test.key-lock", "after"))

	defer test.MockVariableValue(&ConfigLockWait, 100*time.Millisecond)()
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	defer os.Remove(lock)
	err := configSet("test.key-lock", "held")
	require.ErrorContains(t, err, "could not lock config file")
	assert.False(t, gitConfigContains("key-lock = held"))
}

// A lock left by an instance killed while it wrote the config doesn't stop the start once a previous start completed
// the config; it is never removed by the start, as it may be a live instance's.
func TestSyncConfigStaleLock(t *testing.T) {
	defer test.MockProtect(&setting.GitConfig)()
	defer test.MockVariableValue(&ConfigLockWait, 100*time.Millisecond)()
	lock := filepath.Join(HomeDir(), ".gitconfig.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	defer os.Remove(lock)

	setting.GitConfig.Options["stale-lock.key"] = "not-written"
	require.NoError(t, syncGitConfig())
	assert.False(t, gitConfigContains("not-written"))
	assert.FileExists(t, lock)

	// a config that a start didn't complete, or an older version wrote, is not used: the hooks path alone (set early,
	// and by older versions too) doesn't show that receive.hideRefs or safe.directory are there
	require.NoError(t, os.Remove(lock))
	for _, marker := range []string{"", "0"} {
		if marker == "" {
			require.NoError(t, configUnsetAll("gitdepo.configversion", configVersion))
		} else {
			require.NoError(t, configSet("gitdepo.configversion", marker))
		}
		require.NoError(t, os.WriteFile(lock, nil, 0o644))
		require.ErrorContains(t, syncGitConfig(), "was not completed by this version")
		require.NoError(t, os.Remove(lock))
	}
	require.NoError(t, syncGitConfig())
	assert.True(t, gitConfigContains("configversion = "+configVersion), "a complete sync writes the marker")
}

func TestSyncConfig(t *testing.T) {
	defer test.MockProtect(&setting.GitConfig)()

	setting.GitConfig.Options["sync-test.cfg-key-a"] = "CfgValA"
	require.NoError(t, syncGitConfig())
	assert.True(t, gitConfigContains("[sync-test]"))
	assert.True(t, gitConfigContains("cfg-key-a = CfgValA"))
}

func TestSyncConfigGPGFormat(t *testing.T) {
	defer test.MockProtect(&setting.GitConfig)()

	t.Run("No format", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Repository.Signing.Format, "")()
		require.NoError(t, syncGitConfig())
		assert.True(t, gitConfigContains("[gpg]"))
		assert.True(t, gitConfigContains("format = openpgp"))
	})

	t.Run("SSH format", func(t *testing.T) {
		r, err := os.OpenRoot(t.TempDir())
		require.NoError(t, err)
		f, err := r.OpenFile("ssh-keygen", os.O_CREATE|os.O_TRUNC, 0o700)
		require.NoError(t, f.Close())
		require.NoError(t, err)
		t.Setenv("PATH", r.Name())
		defer test.MockVariableValue(&setting.Repository.Signing.Format, "ssh")()

		require.NoError(t, syncGitConfig())
		assert.True(t, gitConfigContains("[gpg]"))
		assert.True(t, gitConfigContains("format = ssh"))

		t.Run("No ssh-keygen binary", func(t *testing.T) {
			require.NoError(t, r.Remove("ssh-keygen"))
			require.ErrorContains(t, syncGitConfig(), "git signing requires a ssh-keygen binary")
		})

		t.Run("Dynamic ssh-keygen binary location", func(t *testing.T) {
			f, err := r.OpenFile("ssh-keygen-2", os.O_CREATE|os.O_TRUNC, 0o700)
			require.NoError(t, f.Close())
			require.NoError(t, err)
			defer test.MockVariableValue(&setting.GitConfig.Options, map[string]string{
				"gpg.ssh.program": "ssh-keygen-2",
			})()
			require.NoError(t, syncGitConfig())
		})
	})

	t.Run("OpenPGP format", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Repository.Signing.Format, "openpgp")()
		require.NoError(t, syncGitConfig())
		assert.True(t, gitConfigContains("[gpg]"))
		assert.True(t, gitConfigContains("format = openpgp"))
	})
}
