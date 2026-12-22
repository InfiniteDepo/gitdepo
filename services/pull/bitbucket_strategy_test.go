// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	"testing"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBitbucketMergeStrategies(t *testing.T) {
	for id, style := range map[string]repo_model.MergeStyle{
		"no-ff":          repo_model.MergeStyleMerge,
		"ff-only":        repo_model.MergeStyleFastForwardOnly,
		"squash":         repo_model.MergeStyleSquash,
		"rebase-no-ff":   repo_model.MergeStyleRebaseMerge,
		"rebase-ff-only": repo_model.MergeStyleRebase,
	} {
		got, err := MergeStyleOfBitbucketStrategy(id)
		require.NoError(t, err, id)
		assert.Equal(t, style, got, id)
		back, ok := BitbucketStrategyOfMergeStyle(style)
		assert.True(t, ok, id)
		assert.Equal(t, id, back)
	}

	for id, hint := range map[string]string{"ff": "use no-ff or ff-only", "squash-ff-only": "use squash"} {
		_, err := MergeStyleOfBitbucketStrategy(id)
		require.ErrorIs(t, err, util.ErrInvalidArgument, id)
		require.ErrorContains(t, err, `"`+id+`" is not supported`)
		require.ErrorContains(t, err, hint)
	}
	for _, id := range []string{"", "merge", "NO-FF", "fast-forward-only"} {
		_, err := MergeStyleOfBitbucketStrategy(id)
		require.ErrorIs(t, err, util.ErrInvalidArgument, id)
		require.ErrorContains(t, err, "unknown merge strategy")
	}

	for _, style := range []repo_model.MergeStyle{repo_model.MergeStyleManuallyMerged, repo_model.MergeStyleRebaseUpdate, ""} {
		_, ok := BitbucketStrategyOfMergeStyle(style)
		assert.False(t, ok, style)
	}
}
