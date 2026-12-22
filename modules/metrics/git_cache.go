// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package metrics

import (
	"forgejo.org/modules/git/packcache"
	"forgejo.org/modules/setting"

	"github.com/prometheus/client_golang/prometheus"
)

// GitCacheCollector exposes the pack cache's counters and content ([git.cache]) of this node.
type GitCacheCollector struct {
	hits, misses, evictions, bytes, entries *prometheus.Desc
}

func NewGitCacheCollector() *GitCacheCollector {
	desc := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc(namespace+"git_cache_"+name, help, nil, nil)
	}
	return &GitCacheCollector{
		hits:      desc("hits_total", "Clone and fetch packs served from the cache, or from an identical build in progress"),
		misses:    desc("misses_total", "Clone and fetch packs built because no cached one matched"),
		evictions: desc("evictions_total", "Cached packs removed to stay under MAX_SIZE or MAX_AGE"),
		bytes:     desc("bytes", "Size of the cached packs"),
		entries:   desc("entries", "Number of cached packs"),
	}
}

func (c *GitCacheCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.hits
	ch <- c.misses
	ch <- c.evictions
	ch <- c.bytes
	ch <- c.entries
}

func (c *GitCacheCollector) Collect(ch chan<- prometheus.Metric) {
	if !setting.GitCache.Enabled {
		return
	}
	s := packcache.GetStats(setting.GitCache.Path)
	ch <- prometheus.MustNewConstMetric(c.hits, prometheus.CounterValue, float64(s.Hits))
	ch <- prometheus.MustNewConstMetric(c.misses, prometheus.CounterValue, float64(s.Misses))
	ch <- prometheus.MustNewConstMetric(c.evictions, prometheus.CounterValue, float64(s.Evictions))
	ch <- prometheus.MustNewConstMetric(c.bytes, prometheus.GaugeValue, float64(s.Bytes))
	ch <- prometheus.MustNewConstMetric(c.entries, prometheus.GaugeValue, float64(s.Entries))
}
