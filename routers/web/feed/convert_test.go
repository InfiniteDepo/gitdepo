// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package feed

import (
	"context"
	"strings"
	"testing"

	activities_model "forgejo.org/models/activities"
	"forgejo.org/modules/markup"
	"forgejo.org/services/contexttest"

	"github.com/stretchr/testify/assert"
)

// The feed asks only for words of the texts it renders: a push's content holds the ID of every commit, which no
// reader sees as text.
func TestPrefetchCommitLinks(t *testing.T) {
	asked := map[int64][]string{}
	markup.Init(&markup.ProcessorHelper{RepoObjectsExist: func(_ context.Context, repoID int64, ids []string) map[string]bool {
		asked[repoID] = append(asked[repoID], ids...)
		return nil
	}})
	defer markup.Init(&markup.ProcessorHelper{})

	id := strings.Repeat("ab12", 10)
	push := func(message string) string {
		return `{"Commits":[{"Sha1":"` + id + `","Message":"` + message + `"}],"HeadCommit":{"Sha1":"` + id + `","Message":"` + message + `"},"CompareURL":"o/r/compare/` + id + `...` + id + `","Len":1}`
	}
	ctx, _ := contexttest.MockContext(t, "/")
	PrefetchCommitLinks(ctx, activities_model.ActionList{
		{RepoID: 1, OpType: activities_model.ActionCommitRepo, Content: push("plain message")},
		{RepoID: 2, OpType: activities_model.ActionMirrorSyncPush, Content: push("reverts 1234abc")},
		{RepoID: 3, OpType: activities_model.ActionCreateIssue, Content: `["7","broken since abcdef1"]`},
		{RepoID: 4, OpType: activities_model.ActionPushTag, Content: id},
		{RepoID: 5, OpType: activities_model.ActionCommentIssue, Content: `["7","see ` + id + `"]`},
	})
	assert.Equal(t, map[int64][]string{2: {"1234abc"}, 3: {"abcdef1"}}, asked)
}
