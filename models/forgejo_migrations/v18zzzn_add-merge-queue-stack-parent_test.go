// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"testing"

	migration_tests "forgejo.org/models/gitea_migrations/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type v18zzznEntryBefore struct {
	ID     int64
	PullID int64
}

func (v18zzznEntryBefore) TableName() string { return "merge_queue_entry" }

func Test_addMergeQueueStackParent(t *testing.T) {
	x, deferable := migration_tests.PrepareTestEnv(t, 0, new(v18zzznEntryBefore))
	defer deferable()
	require.NotNil(t, x)
	_, err := x.Exec("INSERT INTO merge_queue_entry (pull_id) VALUES (7)")
	require.NoError(t, err)

	require.NoError(t, addMergeQueueStackParent(x))

	var rows []map[string]string
	require.NoError(t, x.SQL("SELECT pull_id, stack_parent_id, stack_parent_head FROM merge_queue_entry").Find(&rows))
	assert.Equal(t, []map[string]string{{"pull_id": "7", "stack_parent_id": "0", "stack_parent_head": ""}}, rows)
}
