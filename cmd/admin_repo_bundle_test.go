// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseRestoreTime(t *testing.T) {
	at, err := parseRestoreTime("")
	require.NoError(t, err)
	assert.Zero(t, at)

	at, err = parseRestoreTime("2026-03-04T05:06:07+01:00")
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 3, 4, 4, 6, 7, 0, time.UTC).Unix(), at)

	at, err = parseRestoreTime("2026-03-04")
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 3, 4, 23, 59, 59, 0, time.UTC).Unix(), at)

	_, err = parseRestoreTime("yesterday")
	require.Error(t, err)
}
