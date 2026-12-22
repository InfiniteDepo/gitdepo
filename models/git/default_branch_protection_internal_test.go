// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// copyDefaultProtection must copy every setting changesDefaultProtection compares.
func TestCopyDefaultProtection(t *testing.T) {
	src := &ProtectedBranch{
		RuleName: "main", CanPush: true, EnableWhitelist: true, WhitelistDeployKeys: true, UnprotectedFilePatterns: "**",
		WhitelistUserIDs: []int64{1}, WhitelistTeamIDs: []int64{2}, WhitelistDeployKeyIDs: []int64{3},
		DeleteAllowlistUserIDs: []int64{4}, DeleteAllowlistTeamIDs: []int64{5}, DeleteAllowlistDeployKeyIDs: []int64{6},
		ForcePushAllowlistUserIDs: []int64{7}, ForcePushAllowlistTeamIDs: []int64{8}, ForcePushAllowlistDeployKeyIDs: []int64{9},
	}
	dst := &ProtectedBranch{RuleName: "main"}
	assert.True(t, changesDefaultProtection(src, dst))
	copyDefaultProtection(dst, src)
	assert.False(t, changesDefaultProtection(src, dst))
}
