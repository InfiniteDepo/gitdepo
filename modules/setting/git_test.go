// Copyright 2019 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package setting

import (
	"runtime"
	"testing"
	"time"

	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGitConfig(t *testing.T) {
	defer test.MockProtect(&Git)()
	defer test.MockProtect(&GitConfig)()

	cfg, err := NewConfigProviderFromData(`
[git.config]
a.b = 1
`)
	require.NoError(t, err)
	loadGitFrom(cfg)
	assert.Equal(t, "1", GitConfig.Options["a.b"])
	assert.Equal(t, "histogram", GitConfig.Options["diff.algorithm"])

	cfg, err = NewConfigProviderFromData(`
[git.config]
diff.algorithm = other
`)
	require.NoError(t, err)
	loadGitFrom(cfg)
	assert.Equal(t, "other", GitConfig.Options["diff.algorithm"])

	t.Run("Fsck options", func(t *testing.T) {
		cfg, err := NewConfigProviderFromData(`
[git.config]
receive.fsckObjects = false
fetch.fsck.zeroPaddedFilemode = warn
fsck.missingSpaceBeforeDate = error
`)
		require.NoError(t, err)
		loadGitFrom(cfg)
		assert.Equal(t, "false", GitConfig.Options["receive.fsckobjects"])
		assert.Equal(t, "true", GitConfig.Options["transfer.fsckobjects"])
		assert.NotContains(t, GitConfig.Options, "fetch.fsckobjects")

		assert.Equal(t, "ignore", GitConfig.Options["fsck.badtimezone"])
		assert.Equal(t, "error", GitConfig.Options["fsck.missingspacebeforedate"])
		assert.Equal(t, "ignore", GitConfig.Options["fsck.zeropaddedfilemode"])

		assert.Equal(t, "ignore", GitConfig.Options["receive.fsck.badtimezone"])
		assert.Equal(t, "ignore", GitConfig.Options["receive.fsck.missingspacebeforedate"])
		assert.Equal(t, "ignore", GitConfig.Options["receive.fsck.zeropaddedfilemode"])

		assert.Equal(t, "ignore", GitConfig.Options["fetch.fsck.badtimezone"])
		assert.Equal(t, "ignore", GitConfig.Options["fetch.fsck.missingspacebeforedate"])
		assert.Equal(t, "warn", GitConfig.Options["fetch.fsck.zeropaddedfilemode"])
	})
}

func TestGitReflog(t *testing.T) {
	defer test.MockProtect(&Git)()
	defer test.MockProtect(&GitConfig)()

	// default reflog config.
	cfg, err := NewConfigProviderFromData(``)
	require.NoError(t, err)
	loadGitFrom(cfg)

	assert.Equal(t, "true", GitConfig.GetOption("core.logAllRefUpdates"))
	assert.Equal(t, "90", GitConfig.GetOption("gc.reflogExpire"))
}

func TestGitCache(t *testing.T) {
	defer test.MockProtect(&Git)()
	defer test.MockProtect(&GitConfig)()
	defer test.MockProtect(&GitCache)()
	defer test.MockVariableValue(&AppDataPath, "/data")()

	cfg, err := NewConfigProviderFromData(``)
	require.NoError(t, err)
	loadGitFrom(cfg)
	assert.False(t, GitCache.Enabled)
	assert.Equal(t, "/data/git-cache", GitCache.Path)
	assert.EqualValues(t, 10<<30, GitCache.MaxSize)
	assert.Equal(t, 24*time.Hour, GitCache.MaxAge)

	cfg, err = NewConfigProviderFromData(`
[git.cache]
ENABLED = true
PATH = /ssd/cache/
MAX_SIZE = 500MiB
MAX_AGE = 2h
`)
	require.NoError(t, err)
	loadGitFrom(cfg)
	assert.True(t, GitCache.Enabled)
	assert.Equal(t, "/ssd/cache", GitCache.Path)
	assert.EqualValues(t, 500<<20, GitCache.MaxSize)
	assert.Equal(t, 2*time.Hour, GitCache.MaxAge)
}

func TestGitOperationLimit(t *testing.T) {
	defer test.MockProtect(&Git)()
	defer test.MockProtect(&GitConfig)()

	load := func(data string) {
		cfg, err := NewConfigProviderFromData("[git]\n" + data)
		require.NoError(t, err)
		loadGitFrom(cfg)
	}

	load("")
	assert.Equal(t, 4*runtime.GOMAXPROCS(0), Git.MaxConcurrentOperations)
	assert.Equal(t, time.Minute, Git.OperationQueueTimeout)

	load("MAX_CONCURRENT_OPERATIONS = 7\nOPERATION_QUEUE_TIMEOUT = 60")
	assert.Equal(t, 7, Git.MaxConcurrentOperations)
	assert.Equal(t, time.Minute, Git.OperationQueueTimeout, "a bare number is seconds")

	load("MAX_CONCURRENT_OPERATIONS = 0\nOPERATION_QUEUE_TIMEOUT = 90s")
	assert.Equal(t, 0, Git.MaxConcurrentOperations)
	assert.Equal(t, 90*time.Second, Git.OperationQueueTimeout)

	load("MAX_CONCURRENT_OPERATIONS = -3\nOPERATION_QUEUE_TIMEOUT = 10ms")
	assert.Equal(t, 0, Git.MaxConcurrentOperations, "negative turns the limit off")
	assert.Equal(t, time.Second, Git.OperationQueueTimeout, "at least one second")

	load("OPERATION_QUEUE_TIMEOUT = soon")
	assert.Equal(t, time.Minute, Git.OperationQueueTimeout, "unparsable keeps the default")
}
