// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package metrics

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGitCacheCollector(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "4"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "4", "a.pack"), make([]byte, 10), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "4", "b.pack"), make([]byte, 5), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "4", "c.tmp"), make([]byte, 7), 0o600))
	defer test.MockVariableValue(&setting.GitCache.Path, dir)()

	scrape := func() string {
		reg := prometheus.NewRegistry()
		require.NoError(t, reg.Register(NewGitCacheCollector()))
		rec := httptest.NewRecorder()
		promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		return rec.Body.String()
	}
	assert.NotContains(t, scrape(), "gitea_git_cache", "nothing while the cache is off")

	defer test.MockVariableValue(&setting.GitCache.Enabled, true)()
	body := scrape()
	assert.Contains(t, body, "gitea_git_cache_entries 2")
	assert.Contains(t, body, "gitea_git_cache_bytes 15")
	assert.Contains(t, body, "gitea_git_cache_hits_total 0")
	assert.Contains(t, body, "gitea_git_cache_misses_total 0")
	assert.Contains(t, body, "gitea_git_cache_evictions_total 0")
}
