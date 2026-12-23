// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"strings"
	"testing"

	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shared is an installation whose every shared piece is shared; each case changes one part of it.
const shared = `
[queue]
TYPE = redis
CONN_STR = redis://redis:6379/0
[session]
PROVIDER = db
[cache]
ADAPTER = redis
HOST = redis://redis:6379/1
[storage]
STORAGE_TYPE = azureblob
[indexer]
ISSUE_INDEXER_TYPE = db
`

func localBackendsOf(t *testing.T, ini string) []string {
	t.Helper()
	defer test.MockProtect(&LFS)()
	defer test.MockProtect(&Attachment)()
	defer test.MockProtect(&Avatar)()
	defer test.MockProtect(&RepoAvatar)()
	defer test.MockProtect(&Packages)()
	defer test.MockProtect(&RepoArchive)()
	defer test.MockProtect(&Actions)()
	defer test.MockProtect(&SessionConfig)()
	defer test.MockProtect(&CacheService)()
	defer test.MockProtect(&Indexer)()
	cfg, err := NewConfigProviderFromData(ini)
	require.NoError(t, err)
	require.NoError(t, loadLFSFrom(cfg))
	require.NoError(t, loadAttachmentFrom(cfg))
	require.NoError(t, loadAvatarsFrom(cfg))
	require.NoError(t, loadRepoAvatarFrom(cfg))
	require.NoError(t, loadPackagesFrom(cfg))
	require.NoError(t, loadRepoArchiveFrom(cfg))
	require.NoError(t, loadActionsFrom(cfg))
	loadSessionFrom(cfg)
	loadCacheFrom(cfg)
	loadIndexerFrom(cfg)
	loadTaskFrom(cfg) // writes a [queue.task] TYPE when none is inherited from [queue]
	return localBackends(cfg)
}

func TestLocalBackends(t *testing.T) {
	assert.Empty(t, localBackendsOf(t, shared), "every shared piece is shared")

	for name, tc := range map[string]struct {
		ini  string
		want []string
	}{
		"defaults": {"", []string{
			"[queue] TYPE = level: set TYPE = redis with a CONN_STR every instance reaches",
			"[queue.task] TYPE = persistable-channel: set TYPE = redis with a CONN_STR every instance reaches",
			"[session] PROVIDER = memory: set PROVIDER = db (or redis)",
			"[cache] ADAPTER = memory: set ADAPTER = redis (or memcache) with a HOST every instance reaches",
			"[lfs] STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts",
			"[attachment] STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts",
			"[avatar] STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts",
			"[repo-avatar] STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts",
			"[packages] STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts",
			"[repo-archive] STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts",
			"[actions.logs] STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts",
			"[actions.artifacts] STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts",
			"[indexer] ISSUE_INDEXER_TYPE = bleve: set ISSUE_INDEXER_TYPE = db (or elasticsearch, meilisearch)",
		}},
		"one queue of its own": {shared + "[queue.issue_indexer]\nTYPE = level\n", []string{
			"[queue.issue_indexer] TYPE = level: set TYPE = redis with a CONN_STR every instance reaches",
		}},
		"a queue section that inherits the type": {shared + "[queue.issue_indexer]\nLENGTH = 10\n", nil},
		"the old [task] queue type":              {shared + "[task]\nQUEUE_TYPE = channel\n", nil}, // [queue.task] inherits redis from [queue]
		"channel queue": {shared + "[queue]\nTYPE = channel\n", []string{
			"[queue] TYPE = channel: set TYPE = redis with a CONN_STR every instance reaches",
		}},
		"file sessions": {shared + "[session]\nPROVIDER = file\n", []string{
			"[session] PROVIDER = file: set PROVIDER = db (or redis)",
		}},
		"redis sessions":    {shared + "[session]\nPROVIDER = redis\n", nil},
		"memcache sessions": {shared + "[session]\nPROVIDER = memcache\n", nil},
		"twoqueue cache": {shared + "[cache]\nADAPTER = twoqueue\n", []string{
			"[cache] ADAPTER = twoqueue: set ADAPTER = redis (or memcache) with a HOST every instance reaches",
		}},
		"memcache cache": {shared + "[cache]\nADAPTER = memcache\nHOST = `cache-1:11211;cache-2:11211`\n", nil},
		"memcache on each instance's host": {shared + "[cache]\nADAPTER = memcache\nHOST = `cache-1:11211;127.0.0.1:11211`\n", []string{
			"[cache] HOST = cache-1:11211;127.0.0.1:11211: set a memcache HOST every instance reaches, not a loopback address",
		}},
		"redis cache on localhost": {shared + "[cache]\nHOST = redis://localhost:6379/1\n", []string{
			"[cache] HOST = redis://localhost:6379/1: set a redis HOST every instance reaches, not a loopback address",
		}},
		"redis cache on IPv6 loopback": {shared + "[cache]\nHOST = redis://[::1]:6379/1\n", []string{
			"[cache] HOST = redis://[::1]:6379/1: set a redis HOST every instance reaches, not a loopback address",
		}},
		"one local storage": {shared + "[packages]\nSTORAGE_TYPE = local\n", []string{
			"[packages] STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts",
		}},
		"minio storage":                                 {strings.Replace(shared, "STORAGE_TYPE = azureblob", "STORAGE_TYPE = minio", 1), nil},
		"local storage on a shared volume":              {strings.Replace(shared, "STORAGE_TYPE = azureblob", "STORAGE_TYPE = local\nPATH = /mnt/shared\nSHARED = true", 1), nil},
		"a shared volume inherited by [storage.<name>]": {strings.Replace(shared, "STORAGE_TYPE = azureblob", "STORAGE_TYPE = local\nSHARED = true", 1) + "[storage.packages]\nPATH = /mnt/packages\n", nil},
		"one section's own local storage": {strings.Replace(shared, "STORAGE_TYPE = azureblob", "STORAGE_TYPE = local\nSHARED = true", 1) + "[lfs]\nSHARED = false\n", []string{
			"[lfs] STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts",
		}},
		"SHARED on a section of its own": {shared + "[packages]\nSTORAGE_TYPE = local\nPATH = /mnt/packages\nSHARED = true\n", nil},
		"bleve issue indexer": {shared + "[indexer]\nISSUE_INDEXER_TYPE = bleve\n", []string{
			"[indexer] ISSUE_INDEXER_TYPE = bleve: set ISSUE_INDEXER_TYPE = db (or elasticsearch, meilisearch)",
		}},
		"elasticsearch issue indexer": {shared + "[indexer]\nISSUE_INDEXER_TYPE = elasticsearch\nISSUE_INDEXER_CONN_STR = http://search:9200\n", nil},
		"code indexer off":            {shared + "[indexer]\nREPO_INDEXER_TYPE = bleve\n", nil},
		"bleve code indexer": {shared + "[indexer]\nREPO_INDEXER_ENABLED = true\n", []string{
			"[indexer] REPO_INDEXER_TYPE = bleve: set REPO_INDEXER_TYPE = elasticsearch, or REPO_INDEXER_ENABLED = false",
		}},
		"zoekt code indexer": {shared + "[indexer]\nREPO_INDEXER_ENABLED = true\nREPO_INDEXER_TYPE = zoekt\n", []string{
			"[indexer] REPO_INDEXER_TYPE = zoekt: set REPO_INDEXER_TYPE = elasticsearch, or REPO_INDEXER_ENABLED = false",
		}},
		"elasticsearch code indexer": {shared + "[indexer]\nREPO_INDEXER_ENABLED = true\nREPO_INDEXER_TYPE = elasticsearch\nREPO_INDEXER_CONN_STR = http://search:9200\n", nil},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, localBackendsOf(t, tc.ini))
		})
	}
}

func TestAllowLocalBackends(t *testing.T) {
	defer test.MockProtect(&GlobalLock)()
	for value, want := range map[string]bool{"": false, "false": false, "true": true} {
		cfg, err := NewConfigProviderFromData("[global_lock]\nSERVICE_TYPE = redis\nSERVICE_CONN_STR = redis://redis:6379/0\nALLOW_LOCAL_BACKENDS = " + value)
		require.NoError(t, err)
		require.NoError(t, loadGlobalLockFrom(cfg))
		assert.Equal(t, want, GlobalLock.AllowLocalBackends, value)
	}
}

// With memory locks (one instance) nothing is checked, and with ALLOW_LOCAL_BACKENDS the check only warns.
func TestCheckSharedBackends(t *testing.T) {
	defer test.MockProtect(&GlobalLock)()
	defer test.MockProtect(&SessionConfig)()
	cfg, err := NewConfigProviderFromData("")
	require.NoError(t, err)
	defer test.MockVariableValue(&CfgProvider, cfg)()
	SessionConfig.OriginalProvider = "memory"

	GlobalLock.ServiceType = "memory"
	CheckSharedBackends() // log.Fatal would end the test process

	GlobalLock.ServiceType, GlobalLock.AllowLocalBackends = "redis", true
	CheckSharedBackends()
}
