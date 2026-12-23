// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"fmt"
	"net"
	"net/url"
	"strings"

	"forgejo.org/modules/log"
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
		q, err := GetQueueSettings(rootCfg, name)
		if err == nil && q.Type == "redis" {
			continue
		}
		section := "queue"
		if name != "" {
			section += "." + name
		}
		add("[%s] TYPE = %s: set TYPE = redis with a CONN_STR every instance reaches", section, q.Type)
	}

	if !sharedSessionProviders[SessionConfig.OriginalProvider] {
		add("[session] PROVIDER = %s: set PROVIDER = db (or redis)", SessionConfig.OriginalProvider)
	}

	switch CacheService.Adapter {
	case "redis", "memcache":
		if loopbackHost(CacheService.Conn) {
			add("[cache] HOST = %s: set a %s HOST every instance reaches, not a loopback address", CacheService.Conn, CacheService.Adapter)
		}
	default:
		add("[cache] ADAPTER = %s: set ADAPTER = redis (or memcache) with a HOST every instance reaches", CacheService.Adapter)
	}

	for _, s := range []struct {
		section string
		storage *Storage
	}{
		{"lfs", LFS.Storage},
		{"attachment", Attachment.Storage},
		{"avatar", Avatar.Storage},
		{"repo-avatar", RepoAvatar.Storage},
		{"packages", Packages.Storage},
		{"repo-archive", RepoArchive.Storage},
		{"actions.logs", Actions.LogStorage},
		{"actions.artifacts", Actions.ArtifactStorage},
	} {
		if s.storage != nil && s.storage.Type == LocalStorageType && !s.storage.Shared {
			add("[%s] STORAGE_TYPE = local: set STORAGE_TYPE = azureblob (or minio), or a [storage] section of that type, or SHARED = true if its PATH is on a volume every instance mounts", s.section)
		}
	}

	// the indexes of these indexers are files of one instance: the others would search an index they never update
	if Indexer.IssueType == "bleve" {
		add("[indexer] ISSUE_INDEXER_TYPE = bleve: set ISSUE_INDEXER_TYPE = db (or elasticsearch, meilisearch)")
	}
	if Indexer.RepoIndexerEnabled && (Indexer.RepoType == "bleve" || Indexer.RepoType == "zoekt") {
		add("[indexer] REPO_INDEXER_TYPE = %s: set REPO_INDEXER_TYPE = elasticsearch, or REPO_INDEXER_ENABLED = false", Indexer.RepoType)
	}
	return found
}

// loopbackHost reports whether a cache HOST (a redis URI, or memcache "host:port;host:port") names a loopback
// address, which is a different server on each instance.
func loopbackHost(conn string) bool {
	for part := range strings.SplitSeq(conn, ";") {
		host := strings.TrimSpace(part)
		if u, err := url.Parse(host); err == nil && u.Host != "" {
			host = u.Hostname()
		} else if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if ip := net.ParseIP(host); strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback() {
			return true
		}
	}
	return false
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
