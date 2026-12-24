// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"fmt"
	"net"
	"strings"

	"forgejo.org/modules/log"
	"forgejo.org/modules/nosql"
)

// sharedSessionProviders keep sessions where every instance reads them.
var sharedSessionProviders = map[string]bool{"db": true, "redis": true, "mysql": true, "postgres": true, "couchbase": true, "memcache": true}

// localBackends lists the settings that keep state in one instance, and what to set instead: with
// [global_lock] SERVICE_TYPE = redis the installation runs several instances, and each would see only its own.
func localBackends(rootCfg ConfigProvider) []string {
	var found []string
	add := func(format string, args ...any) { found = append(found, fmt.Sprintf(format, args...)) }

	queues := []string{""} // the [queue] section, the default of every queue, and the queues that set their own type
	for _, sec := range rootCfg.Sections() {
		if name, ok := strings.CutPrefix(sec.Name(), "queue."); ok && ConfigSectionKey(sec, "TYPE") != nil {
			queues = append(queues, name)
		}
	}
	for _, name := range queues {
		section := "queue"
		if name != "" {
			section += "." + name
		}
		q, err := GetQueueSettings(rootCfg, name)
		switch {
		case err != nil:
			add("[%s]: %v", section, err)
		case q.Type == "dummy" || q.Type == "immediate":
			add("[%s] TYPE = %s: not for production; set TYPE = redis with a CONN_STR every instance reaches", section, q.Type)
		case q.Type != "redis":
			add("[%s] TYPE = %s: set TYPE = redis with a CONN_STR every instance reaches", section, q.Type)
		case localRedis(q.ConnStr):
			add("[%s] CONN_STR = %s: set a CONN_STR every instance reaches, not a loopback address or a socket", section, redisAddr(q.ConnStr))
		}
	}

	// PROVIDER_CONFIG as set: loadSessionFrom replaces SessionConfig.ProviderConfig with its own JSON
	sessionConn := strings.Trim(ConfigSectionKeyString(rootCfg.Section("session"), "PROVIDER_CONFIG"), "\" ")
	switch provider := SessionConfig.OriginalProvider; {
	case !sharedSessionProviders[provider]:
		add("[session] PROVIDER = %s: set PROVIDER = db (or redis)", provider)
	case provider == "redis" && localRedis(sessionConn):
		add("[session] PROVIDER_CONFIG = %s: set a redis PROVIDER_CONFIG every instance reaches, not a loopback address or a socket", redisAddr(sessionConn))
	case provider == "memcache" && localMemcache(sessionConn):
		add("[session] PROVIDER_CONFIG = %s: set a memcache PROVIDER_CONFIG every instance reaches, not a loopback address or a socket", sessionConn)
	}

	switch CacheService.Adapter {
	case "redis":
		if localRedis(CacheService.Conn) {
			add("[cache] HOST = %s: set a redis HOST every instance reaches, not a loopback address or a socket", redisAddr(CacheService.Conn))
		}
	case "memcache":
		if localMemcache(CacheService.Conn) {
			add("[cache] HOST = %s: set a memcache HOST every instance reaches, not a loopback address or a socket", CacheService.Conn)
		}
	default:
		add("[cache] ADAPTER = %s: set ADAPTER = redis (or memcache) with a HOST every instance reaches", CacheService.Adapter)
	}

	for _, s := range []struct {
		section string
		storage *Storage
		used    bool
	}{
		{"lfs", LFS.Storage, LFS.StartServer},
		{"attachment", Attachment.Storage, Attachment.Enabled},
		{"avatar", Avatar.Storage, true},
		{"repo-avatar", RepoAvatar.Storage, true},
		{"packages", Packages.Storage, Packages.Enabled},
		{"repo-archive", RepoArchive.Storage, true},
		{"backups", Backups.Storage, Backups.Enabled},
		{"storage.actions_log", Actions.LogStorage, Actions.Enabled},
		{"actions.artifacts", Actions.ArtifactStorage, Actions.Enabled},
	} {
		if s.used && s.storage != nil && s.storage.Type == LocalStorageType && !s.storage.Shared {
			add("[%s] STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts", s.section)
		}
	}

	// the indexes of these indexers are files of one instance: the others would search an index they never update
	if Indexer.IssueType == "bleve" {
		add("[indexer] ISSUE_INDEXER_TYPE = bleve: set ISSUE_INDEXER_TYPE = db (or elasticsearch, meilisearch)")
	}
	// search pods hold one index each, and the instances that list them hold none
	if Indexer.RepoIndexerEnabled && (Indexer.RepoType == "bleve" || Indexer.RepoType == "zoekt") && len(Indexer.RepoSearchPods) == 0 && !Indexer.RepoSearchPod {
		add("[indexer] REPO_INDEXER_TYPE = %s: set REPO_INDEXER_TYPE = elasticsearch, or REPO_INDEXER_ENABLED = false", Indexer.RepoType)
	}
	return found
}

// localRedis reports whether a redis connection string, in any form the redis client takes (empty means
// 127.0.0.1), reaches a server of this instance only: a unix socket or a loopback address.
func localRedis(conn string) bool {
	uri := nosql.ToRedisURI(conn)
	if uri.Scheme == "redis+socket" {
		return true
	}
	for host := range strings.SplitSeq(uri.Host, ",") { // redis+cluster and redis+sentinel list several
		if loopback(host) {
			return true
		}
	}
	return false
}

// redisAddr is a redis connection string to show: normalized, without its password.
func redisAddr(conn string) string {
	return nosql.ToRedisURI(conn).Redacted()
}

// localMemcache reports whether a memcache server list ("host:port;host:port", empty means none set) names a
// loopback address or a unix socket (a path).
func localMemcache(conn string) bool {
	if strings.TrimSpace(conn) == "" {
		return true
	}
	for host := range strings.SplitSeq(conn, ";") {
		if loopback(host) || strings.Contains(host, "/") {
			return true
		}
	}
	return false
}

// loopback reports whether a "host[:port]" names a loopback address, which is a different server on each instance.
func loopback(hostPort string) bool {
	host := strings.TrimSpace(hostPort)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

// CheckSharedBackends refuses to start an instance of an installation with several instances ([global_lock]
// SERVICE_TYPE = redis) that keeps queues, sessions, cache or files to itself. [global_lock] ALLOW_LOCAL_BACKENDS
// turns the refusal into warnings, for several instances on one host in tests.
func CheckSharedBackends() {
	if GlobalLock.ServiceType != "redis" {
		return
	}
	found := localBackends(CfgProvider)
	if len(found) == 0 {
		return
	}
	msg := "[global_lock] SERVICE_TYPE = redis runs several instances, but these settings keep state in one instance:\n  " +
		strings.Join(found, "\n  ") + "\nSee docs/high-availability.md."
	if GlobalLock.AllowLocalBackends {
		log.Warn("%s\n[global_lock] ALLOW_LOCAL_BACKENDS = true: starting anyway.", msg)
		return
	}
	log.Fatal("%s\nTo start anyway (several instances on one host, for tests), set [global_lock] ALLOW_LOCAL_BACKENDS = true.", msg)
}
