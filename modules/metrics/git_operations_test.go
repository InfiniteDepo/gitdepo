// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package metrics

import (
	"net/http/httptest"
	"testing"

	"forgejo.org/modules/git"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGitOperationsCollector(t *testing.T) {
	reg := prometheus.NewRegistry()
	require.NoError(t, reg.Register(NewGitOperationsCollector()))
	git.OperationsInFlight.Add(2)
	defer git.OperationsInFlight.Add(-2)
	git.OperationsRefused.Add(5)
	defer git.OperationsRefused.Add(-5)

	rec := httptest.NewRecorder()
	promhttp.HandlerFor(reg, promhttp.HandlerOpts{}).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	assert.Contains(t, rec.Body.String(), "gitea_git_operations_in_flight 2")
	assert.Contains(t, rec.Body.String(), "gitea_git_operations_refused_total 5")
}
