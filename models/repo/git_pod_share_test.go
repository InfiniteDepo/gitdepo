// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestShareOwnerID(t *testing.T) {
	for share, id := range map[string]int64{
		"o-3-direct": 3, "u-7": 7, "p-1": 0, "p-1-o3": 0, "o-3": 0, "o-3-directx": 0, "": 0, "u-": 0, "x-3": 0,
	} {
		assert.Equal(t, id, ShareOwnerID(share), share)
	}
}
