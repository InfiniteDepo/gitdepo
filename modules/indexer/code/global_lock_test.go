// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"context"
	"testing"
	"time"

	"forgejo.org/modules/globallock/globallocktest"

	"github.com/stretchr/testify/require"
)

// A run for a repository waits while another instance indexes it.
func TestIndexWaitsForOtherInstance(t *testing.T) {
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			globallocktest.Hold(t, globallocktest.Instances(t, backend), "code_indexer_1")
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			require.ErrorIs(t, index(ctx, nil, 1), context.DeadlineExceeded)
		})
	}
}
