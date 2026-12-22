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

	release, err := AcquireOperation(t.Context())
	require.NoError(t, err)

	refused := OperationsRefused.Load()
	_, err = AcquireOperation(t.Context())
	require.ErrorIs(t, err, ErrServerBusy)
	assert.Equal(t, refused+1, OperationsRefused.Load())

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = AcquireOperation(ctx)
	require.ErrorIs(t, err, context.Canceled)

	release()
	release, err = AcquireOperation(t.Context())
	require.NoError(t, err)
	release()

	t.Run("release once", func(t *testing.T) {
		release, err := AcquireOperation(t.Context())
		require.NoError(t, err)
		assert.EqualValues(t, 1, OperationsInFlight.Load())
		release()
		release() // a second call must not free a slot held by someone else
		assert.EqualValues(t, 0, OperationsInFlight.Load())

		release, err = AcquireOperation(t.Context())
		require.NoError(t, err)
		defer release()
		_, err = AcquireOperation(t.Context())
		require.ErrorIs(t, err, ErrServerBusy)
	})

	t.Run("released on panic", func(t *testing.T) {
		func() {
			defer func() { assert.NotNil(t, recover()) }()
			release, err := AcquireOperation(t.Context())
			require.NoError(t, err)
			defer release()
			panic("operation failed")
		}()
		release, err := AcquireOperation(t.Context())
		require.NoError(t, err)
		release()
	})

	t.Run("cancel while waiting", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Git.OperationQueueTimeout, time.Minute)()
		release, err := AcquireOperation(t.Context())
		require.NoError(t, err)
		refused := OperationsRefused.Load()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error)
		go func() {
			_, err := AcquireOperation(ctx)
			done <- err
		}()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		assert.Equal(t, refused, OperationsRefused.Load(), "a cancelled wait is no refusal")

		release()
		release, err = AcquireOperation(t.Context())
		require.NoError(t, err, "the cancelled waiter must not keep a slot")
		release()
	})

	t.Run("no limit", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Git.MaxConcurrentOperations, 0)()
		for range 3 {
			_, err := AcquireOperation(t.Context())
			assert.NoError(t, err)
		}
	})
}
