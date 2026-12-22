// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"context"
	"testing"
	"time"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAcquireOperation(t *testing.T) {
	defer test.MockVariableValue(&setting.Git.MaxConcurrentOperations, 1)()
	defer test.MockVariableValue(&setting.Git.OperationQueueTimeout, 50*time.Millisecond)()

	release, err := AcquireOperation(t.Context(), "a")
	require.NoError(t, err)

	refused := OperationsRefused.Load()
	_, err = AcquireOperation(t.Context(), "b")
	require.ErrorIs(t, err, ErrServerBusy, "every slot is taken")
	assert.Equal(t, refused+1, OperationsRefused.Load())
	assert.True(t, OperationsFull())
	assert.Equal(t, refused+2, OperationsRefused.Load(), "a refusal at ref discovery counts too")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = AcquireOperation(ctx, "a")
	require.ErrorIs(t, err, context.Canceled)

	release()
	release, err = AcquireOperation(t.Context(), "a")
	require.NoError(t, err)
	release()

	t.Run("release once", func(t *testing.T) {
		release, err := AcquireOperation(t.Context(), "a")
		require.NoError(t, err)
		assert.EqualValues(t, 1, OperationsInFlight.Load())
		release()
		release() // a second call must not free a slot held by someone else
		assert.EqualValues(t, 0, OperationsInFlight.Load())

		release, err = AcquireOperation(t.Context(), "a")
		require.NoError(t, err)
		defer release()
		_, err = AcquireOperation(t.Context(), "a")
		require.ErrorIs(t, err, ErrServerBusy)
	})

	t.Run("released on panic", func(t *testing.T) {
		func() {
			defer func() { assert.NotNil(t, recover()) }()
			release, err := AcquireOperation(t.Context(), "a")
			require.NoError(t, err)
			defer release()
			panic("operation failed")
		}()
		release, err := AcquireOperation(t.Context(), "a")
		require.NoError(t, err)
		release()
	})

	t.Run("cancel while waiting", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Git.OperationQueueTimeout, time.Minute)()
		release, err := AcquireOperation(t.Context(), "a")
		require.NoError(t, err)
		refused := OperationsRefused.Load()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() {
			_, err := AcquireOperation(ctx, "a")
			done <- err
		}()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		assert.Equal(t, refused, OperationsRefused.Load(), "a cancelled wait is no refusal")

		release()
		release, err = AcquireOperation(t.Context(), "a")
		require.NoError(t, err, "the cancelled waiter must not keep a slot")
		release()
	})

	t.Run("one holder gets a quarter", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Git.MaxConcurrentOperations, 8)()
		assert.Equal(t, 2, HolderCap(8))
		assert.Equal(t, 1, HolderCap(3))
		var releases []func()
		for range 2 {
			release, err := AcquireOperation(t.Context(), "a")
			require.NoError(t, err)
			releases = append(releases, release)
		}
		_, err := AcquireOperation(t.Context(), "a")
		require.ErrorIs(t, err, ErrServerBusy, "a holder at its cap waits, then is refused")
		assert.False(t, OperationsFull(), "other holders still get slots")
		release, err := AcquireOperation(t.Context(), "b")
		require.NoError(t, err)
		releases = append(releases, release)

		// a holder waiting at its cap gets the slot its other operation frees
		got := make(chan error)
		go func() {
			release, err := AcquireOperation(t.Context(), "a")
			if err == nil {
				release()
			}
			got <- err
		}()
		releases[0]()
		require.NoError(t, <-got)

		for _, release := range releases {
			release()
		}
		operationMu.Lock()
		assert.Empty(t, holders, "holders without slots are forgotten")
		operationMu.Unlock()
	})

	t.Run("no limit", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Git.MaxConcurrentOperations, 0)()
		for range 3 {
			_, err := AcquireOperation(t.Context(), "a")
			assert.NoError(t, err)
		}
	})
}
