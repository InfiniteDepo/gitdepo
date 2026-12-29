// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package convert

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"

	"code.forgejo.org/xorm/xorm/contexts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// typeQueryHook counts the queries of the issue type and field value tables until the test ends.
type typeQueryHook struct {
	n   atomic.Int64
	off atomic.Bool
}

func (h *typeQueryHook) BeforeProcess(c *contexts.ContextHook) (context.Context, error) {
	if !h.off.Load() && (strings.Contains(c.SQL, "issue_type") || strings.Contains(c.SQL, "issue_field")) {
		h.n.Add(1)
	}
	return db.TracingHook{}.BeforeProcess(c)
}
func (*typeQueryHook) AfterProcess(*contexts.ContextHook) error { return nil }

func TestToAPIIssueListLoadsTypesOnce(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := db.DefaultContext
	doer := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	it := &issues_model.IssueType{OrgID: 3, Name: "Bug"}
	require.NoError(t, issues_model.SaveIssueType(ctx, it))
	f := &issues_model.IssueField{OrgID: 3, Name: "Priority", Type: issues_model.IssueFieldTypeSingleSelect, Options: []*issues_model.IssueFieldOption{{Name: "High"}}}
	require.NoError(t, issues_model.SaveIssueField(ctx, f))
	for _, id := range []int64{6, 16, 17} { // org3's repo3 and repo21
		issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: id})
		_, err := issues_model.ChangeIssueTypeAndFields(ctx, doer, issue, 3, &it.ID, map[int64]string{f.ID: "high"}, false)
		require.NoError(t, err)
	}

	engine, err := db.GetMasterEngine(db.GetEngine(ctx))
	require.NoError(t, err)
	h := &typeQueryHook{}
	engine.AddHook(h)
	t.Cleanup(func() { h.off.Store(true) })
	count := func(ids ...int64) int64 {
		issues, err := issues_model.GetIssuesByIDs(ctx, ids, true)
		require.NoError(t, err)
		h.n.Store(0)
		list := ToAPIIssueList(ctx, doer, issues)
		for _, issue := range list {
			require.NotNil(t, issue.Type, issue.ID)
			assert.Equal(t, "Bug", issue.Type.Name)
			require.Len(t, issue.Fields, 1)
			assert.Equal(t, "High", issue.Fields[0].Value)
		}
		return h.n.Load()
	}
	one := count(6)
	assert.Equal(t, one, count(6, 16, 17))
	assert.LessOrEqual(t, one, int64(4)) // types, values, fields, options
}
