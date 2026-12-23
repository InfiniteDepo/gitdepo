// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package mailer

import (
	"testing"
	"time"

	"forgejo.org/modules/globallock/globallocktest"
	"forgejo.org/modules/timeutil"

	mc "code.forgejo.org/go-chi/cache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The daily count of a person's notices is taken under its global lock, so two instances sharing a Redis cache don't
// both seed it: a count that another instance is taking waits for it.
func TestTakePosterSlotWaitsForOtherInstance(t *testing.T) {
	timeutil.MockSet(time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC))
	defer timeutil.MockUnset()
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			c, err := mc.NewCacher(mc.Options{Adapter: "memory"})
			require.NoError(t, err)
			release := globallocktest.Hold(t, globallocktest.Instances(t, backend), "secret_poster_notices_79_2026-11-02")
			done := make(chan bool, 1)
			go func() { done <- takePosterSlotIn(c, 79) }()
			select {
			case <-done:
				t.Fatal("the count didn't wait for the other instance")
			case <-time.After(300 * time.Millisecond):
			}
			release()
			select {
			case ok := <-done:
				assert.True(t, ok)
			case <-time.After(10 * time.Second):
				t.Fatal("the count didn't go on after the other instance released it")
			}
		})
	}
}
