// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package mergequeue

import (
	"testing"

	pull_model "forgejo.org/models/pull"

	"github.com/stretchr/testify/assert"
)

func TestStackOrphans(t *testing.T) {
	// an entry of pull request pull stacked on parent (0 = none); merged: its parent merged
	entry := func(pull, parent int64, merged bool) *item {
		return &item{MergeQueueEntry: &pull_model.MergeQueueEntry{PullID: pull, StackParentID: parent}, parentMerged: merged}
	}
	pulls := func(items []*item) []int64 {
		ids := make([]int64, 0, len(items))
		for _, it := range items {
			ids = append(ids, it.PullID)
		}
		return ids
	}

	t.Run("Stack in order", func(t *testing.T) {
		kept, orphans := stackOrphans([]*item{entry(1, 0, false), entry(2, 1, false), entry(3, 2, false)})
		assert.Equal(t, []int64{1, 2, 3}, pulls(kept))
		assert.Empty(t, orphans)
	})

	t.Run("Other entries between", func(t *testing.T) {
		kept, orphans := stackOrphans([]*item{entry(1, 0, false), entry(9, 0, false), entry(2, 1, false), entry(8, 0, false), entry(3, 2, false)})
		assert.Equal(t, []int64{1, 9, 2, 8, 3}, pulls(kept))
		assert.Empty(t, orphans)
	})

	t.Run("Parent merged", func(t *testing.T) {
		kept, orphans := stackOrphans([]*item{entry(2, 1, true), entry(3, 2, false)})
		assert.Equal(t, []int64{2, 3}, pulls(kept))
		assert.Empty(t, orphans)
	})

	t.Run("Middle left", func(t *testing.T) {
		// 2 left the queue: 3 is stacked on it, 4 on 3, so both go; 9 is no part of the stack
		kept, orphans := stackOrphans([]*item{entry(1, 0, false), entry(3, 2, false), entry(9, 0, false), entry(4, 3, false)})
		assert.Equal(t, []int64{1, 9}, pulls(kept))
		assert.Equal(t, []int64{3, 4}, pulls(orphans))
	})

	t.Run("Bottom left", func(t *testing.T) {
		kept, orphans := stackOrphans([]*item{entry(2, 1, false), entry(3, 2, false)})
		assert.Empty(t, kept)
		assert.Equal(t, []int64{2, 3}, pulls(orphans))
	})

	t.Run("Parent behind", func(t *testing.T) {
		// the one below was taken out and added again: it is behind now, so the one stacked on it can't be tested on it
		kept, orphans := stackOrphans([]*item{entry(2, 1, false), entry(1, 0, false)})
		assert.Equal(t, []int64{1}, pulls(kept))
		assert.Equal(t, []int64{2}, pulls(orphans))
	})

	t.Run("Empty", func(t *testing.T) {
		kept, orphans := stackOrphans(nil)
		assert.Empty(t, kept)
		assert.Empty(t, orphans)
	})
}
