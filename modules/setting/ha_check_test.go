// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"path"
	"strings"
	"testing"

	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// shared is an installation whose every shared piece is shared; each case changes one part of it.
const shared = `
[server]
LFS_START_SERVER = true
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

// with replaces the first line in shared that starts with the key of each "KEY = value" (in the order of shared).
func with(lines ...string) string {
	ini := shared
	for _, line := range lines {
		key, _, _ := strings.Cut(line, " =")
		i := strings.Index(ini, "\n"+key+" =")
		if i < 0 {
			panic(key)
		}
		end := strings.Index(ini[i+1:], "\n") + i + 1
		ini = ini[:i+1] + line + ini[end:]
	}
	return ini
}

const localStorage = " STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts"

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
	defer test.MockVariableValue(&SecretKey, "an installation's own key")()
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
			"[attachment]" + localStorage, // LFS is off by default
			"[avatar]" + localStorage,
			"[repo-avatar]" + localStorage,
			"[packages]" + localStorage,
			"[repo-archive]" + localStorage,
			"[storage.actions_log]" + localStorage,
			"[actions.artifacts]" + localStorage,
			"[indexer] ISSUE_INDEXER_TYPE = bleve: set ISSUE_INDEXER_TYPE = db (or elasticsearch, meilisearch)",
		}},

		// queues
		"one queue of its own": {shared + "[queue.issue_indexer]\nTYPE = level\n", []string{
			"[queue.issue_indexer] TYPE = level: set TYPE = redis with a CONN_STR every instance reaches",
		}},
		"a queue section that inherits the type": {shared + "[queue.issue_indexer]\nLENGTH = 10\n", nil},
		"the old [task] queue type":              {shared + "[task]\nQUEUE_TYPE = channel\n", nil}, // [queue.task] inherits redis from [queue]
		"channel queue": {with("TYPE = channel"), []string{
			"[queue] TYPE = channel: set TYPE = redis with a CONN_STR every instance reaches",
		}},
		"immediate queue": {with("TYPE = immediate"), []string{
			"[queue] TYPE = immediate: not for production; set TYPE = redis with a CONN_STR every instance reaches",
		}},
		"dummy queue": {shared + "[queue.mail]\nTYPE = dummy\n", []string{
			"[queue.mail] TYPE = dummy: not for production; set TYPE = redis with a CONN_STR every instance reaches",
		}},
		"redis queue without CONN_STR": {with("CONN_STR ="), []string{
			"[queue] CONN_STR = redis://127.0.0.1:6379/0: set a CONN_STR every instance reaches, not a loopback address or a socket",
		}},
		"redis queue on loopback": {with("CONN_STR = redis://:secret@localhost:6379/0"), []string{
			"[queue] CONN_STR = redis://:xxxxx@localhost:6379/0: set a CONN_STR every instance reaches, not a loopback address or a socket",
		}},
		// without a [queue] TYPE, [task] QUEUE_TYPE = redis makes [queue.task] redis, with a CONN_STR of 127.0.0.1
		"the old [task] redis queue": {strings.Replace(shared, "[queue]\nTYPE = redis\nCONN_STR = redis://redis:6379/0\n", "", 1) + "[task]\nQUEUE_TYPE = redis\n", []string{
			"[queue] TYPE = level: set TYPE = redis with a CONN_STR every instance reaches",
			"[queue.task] CONN_STR = redis://127.0.0.1:6379/0: set a CONN_STR every instance reaches, not a loopback address or a socket",
		}},

		// sessions
		"file sessions": {with("PROVIDER = file"), []string{
			"[session] PROVIDER = file: set PROVIDER = db (or redis)",
		}},
		"redis sessions": {with("PROVIDER = redis\nPROVIDER_CONFIG = redis://redis:6379/2"), nil},
		"redis sessions without PROVIDER_CONFIG": {with("PROVIDER = redis"), []string{
			"[session] PROVIDER_CONFIG = redis://127.0.0.1:6379/0: set a redis PROVIDER_CONFIG every instance reaches, not a loopback address or a socket",
		}},
		"redis sessions on loopback, old form": {with("PROVIDER = redis\nPROVIDER_CONFIG = network=tcp,addr=127.0.0.1:6379,password=secret,db=0"), []string{
			"[session] PROVIDER_CONFIG = redis://:xxxxx@127.0.0.1:6379/0: set a redis PROVIDER_CONFIG every instance reaches, not a loopback address or a socket",
		}},
		"memcache sessions": {with("PROVIDER = memcache\nPROVIDER_CONFIG = cache:11211"), nil},
		"memcache sessions without PROVIDER_CONFIG": {with("PROVIDER = memcache"), []string{ // the default is a path: a socket
			"[session] PROVIDER_CONFIG = " + path.Join(AppDataPath, "sessions") + ": set a memcache PROVIDER_CONFIG every instance reaches, not a loopback address or a socket",
		}},
		"memcache cache without HOST": {with("ADAPTER = memcache", "HOST ="), []string{
			"[cache] HOST = : set a memcache HOST every instance reaches, not a loopback address or a socket",
		}},
		"memcache sessions on loopback": {with("PROVIDER = memcache\nPROVIDER_CONFIG = 127.0.0.1:11211"), []string{
			"[session] PROVIDER_CONFIG = 127.0.0.1:11211: set a memcache PROVIDER_CONFIG every instance reaches, not a loopback address or a socket",
		}},

		// cache
		"twoqueue cache": {with("ADAPTER = twoqueue"), []string{
			"[cache] ADAPTER = twoqueue: set ADAPTER = redis (or memcache) with a HOST every instance reaches",
		}},
		"memcache cache": {with("ADAPTER = memcache", "HOST = `cache-1:11211;cache-2:11211`"), nil},
		"memcache on each instance's host": {with("ADAPTER = memcache", "HOST = `cache-1:11211;127.0.0.1:11211`"), []string{
			"[cache] HOST = cache-1:11211;127.0.0.1:11211: set a memcache HOST every instance reaches, not a loopback address or a socket",
		}},
		"redis cache without HOST": {with("HOST ="), []string{
			"[cache] HOST = redis://127.0.0.1:6379/0: set a redis HOST every instance reaches, not a loopback address or a socket",
		}},
		"redis cache on localhost": {with("HOST = redis://localhost:6379/1"), []string{
			"[cache] HOST = redis://localhost:6379/1: set a redis HOST every instance reaches, not a loopback address or a socket",
		}},
		"redis cache on IPv6 loopback": {with("HOST = redis://[::1]:6379/1"), []string{
			"[cache] HOST = redis://[::1]:6379/1: set a redis HOST every instance reaches, not a loopback address or a socket",
		}},
		"redis cache, old addrs form": {with("HOST = addrs=127.0.0.1:6379 db=0"), []string{
			"[cache] HOST = redis://127.0.0.1:6379/0: set a redis HOST every instance reaches, not a loopback address or a socket",
		}},
		"redis cache, old addrs form, shared": {with("HOST = addrs=redis:6379 db=0"), nil},
		"redis cache on a socket": {with("HOST = redis+socket:///run/redis.sock"), []string{
			"[cache] HOST = redis+socket:///run/redis.sock: set a redis HOST every instance reaches, not a loopback address or a socket",
		}},
		"redis cluster with a loopback node": {with("HOST = redis+cluster://redis-1:6379,localhost:6380"), []string{
			"[cache] HOST = redis+cluster://redis-1:6379,localhost:6380: set a redis HOST every instance reaches, not a loopback address or a socket",
		}},
		"redis cluster": {with("HOST = redis+cluster://redis-1:6379,redis-2:6379"), nil},

		// storage
		"one local storage":                                      {shared + "[packages]\nSTORAGE_TYPE = local\n", []string{"[packages]" + localStorage}},
		"minio storage":                                          {with("STORAGE_TYPE = minio"), nil},
		"local storage on a shared volume":                       {with("STORAGE_TYPE = local\nPATH = /mnt/shared\nSHARED = true"), nil},
		"a shared volume inherited by [storage.<name>]":          {with("STORAGE_TYPE = local\nSHARED = true") + "[storage.packages]\nPATH = /mnt/packages\n", nil},
		"a shared volume inherited by a section of its own type": {with("STORAGE_TYPE = local\nSHARED = true") + "[lfs]\nSTORAGE_TYPE = local\nPATH = /mnt/lfs\n[attachment]\nSTORAGE_TYPE = local\n", nil},
		"one section's own local storage":                        {with("STORAGE_TYPE = local\nSHARED = true") + "[lfs]\nSHARED = false\n", []string{"[lfs]" + localStorage}},
		"SHARED on a section of its own":                         {shared + "[packages]\nSTORAGE_TYPE = local\nPATH = /mnt/packages\nSHARED = true\n", nil},
		"switched-off features": {with("LFS_START_SERVER = false", "STORAGE_TYPE = local") +
			"[attachment]\nENABLED = false\n[packages]\nENABLED = false\n[actions]\nENABLED = false\n", []string{
			"[avatar]" + localStorage,
			"[repo-avatar]" + localStorage,
			"[repo-archive]" + localStorage,
		}},

		// indexers
		"bleve issue indexer": {with("ISSUE_INDEXER_TYPE = bleve"), []string{
			"[indexer] ISSUE_INDEXER_TYPE = bleve: set ISSUE_INDEXER_TYPE = db (or elasticsearch, meilisearch)",
		}},
		"elasticsearch issue indexer": {with("ISSUE_INDEXER_TYPE = elasticsearch\nISSUE_INDEXER_CONN_STR = http://search:9200"), nil},
		"code indexer off":            {shared + "REPO_INDEXER_TYPE = bleve\n", nil},
		"bleve code indexer": {shared + "REPO_INDEXER_ENABLED = true\n", []string{
			"[indexer] REPO_INDEXER_TYPE = bleve: set REPO_INDEXER_TYPE = elasticsearch, or REPO_INDEXER_ENABLED = false",
		}},
		"zoekt code indexer": {shared + "REPO_INDEXER_ENABLED = true\nREPO_INDEXER_TYPE = zoekt\n", []string{
			"[indexer] REPO_INDEXER_TYPE = zoekt: set REPO_INDEXER_TYPE = elasticsearch, or REPO_INDEXER_ENABLED = false",
		}},
		"zoekt on search pods":       {shared + "REPO_INDEXER_ENABLED = true\nREPO_INDEXER_TYPE = zoekt\nREPO_INDEXER_SEARCH_PODS = http://search-0.search:3000\n", nil},
		"a search pod":               {shared + "REPO_INDEXER_ENABLED = true\nREPO_INDEXER_TYPE = zoekt\nREPO_INDEXER_SEARCH_POD = true\nREPO_INDEXER_CONTENT_URL = http://gitdepo-http:3000\n", nil},
		"elasticsearch code indexer": {shared + "REPO_INDEXER_ENABLED = true\nREPO_INDEXER_TYPE = elasticsearch\nREPO_INDEXER_CONN_STR = http://search:9200\n", nil},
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
