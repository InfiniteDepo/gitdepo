// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package stats

import (
	"testing"
	"time"

	"forgejo.org/models/unittest"
	"forgejo.org/modules/globallock/globallocktest"

	"github.com/stretchr/testify/require"
)

// The stats of a repository are computed by one instance at a time: a run waits while another instance holds them.
func TestRepoStatsWaitForOtherInstance(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			release := globallocktest.Hold(t, globallocktest.Instances(t, backend), "repo_stats_1")
			done := make(chan error, 1)
			go func() { done <- (&DBIndexer{}).Index(1) }()
			select {
			case <-done:
				t.Fatal("the run didn't wait for the other instance")
			case <-time.After(300 * time.Millisecond):
			}
			release()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(30 * time.Second):
				t.Fatal("the run didn't start after the other instance released it")
			}
		})
	}
}
