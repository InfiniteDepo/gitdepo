// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"testing"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckRequiredWorkflowContent(t *testing.T) {
	const jobs = "jobs:\n  check:\n    runs-on: docker\n    steps:\n"
	require.NoError(t, checkRequiredWorkflowContent([]byte("on: [pull_request, push]\n"+jobs+"      - uses: actions/checkout@v4\n      - run: make lint\n")))
	for name, content := range map[string]string{
		"no pull_request": "on: push\n" + jobs + "      - run: make lint\n",
		"local action":    "on: pull_request\n" + jobs + "      - uses: ./.forgejo/actions/lint\n",
		"invalid":         "on: pull_request\njobs: [\n",
	} {
		err := checkRequiredWorkflowContent([]byte(content))
		require.ErrorIs(t, err, util.ErrInvalidArgument, name)
		assert.Equal(t, RequiredReasonSourceMissing, RequiredWorkflowReason(err), name)
	}
}

func TestRequiredJobWorkflowRef(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	const sha = "0123456789abcdef0123456789abcdef01234567"
	rw := &actions_model.RequiredWorkflow{OwnerID: 3, Name: "Licence", RepoID: 3, Path: ".forgejo/workflows/licence.yml", Ref: "refs/tags/v1"}
	require.NoError(t, db.Insert(db.DefaultContext, rw))
	run := &actions_model.ActionRun{
		RequiredWorkflowID: rw.ID, RequiredWorkflowRepoID: 3, WorkflowDirectory: ".forgejo/workflows", WorkflowID: "licence.yml",
		WorkflowSourceCommit: optional.Some(sha),
	}
	ref, gotSHA, err := requiredJobWorkflowRef(db.DefaultContext, run)
	require.NoError(t, err)
	assert.Equal(t, "org3/repo3/.forgejo/workflows/licence.yml@refs/tags/v1", ref)
	assert.Equal(t, sha, gotSHA)

	_, err = db.GetEngine(db.DefaultContext).ID(rw.ID).Delete(rw)
	require.NoError(t, err)
	ref, _, err = requiredJobWorkflowRef(db.DefaultContext, run)
	require.NoError(t, err)
	assert.Equal(t, "org3/repo3/.forgejo/workflows/licence.yml@"+sha, ref, "the commit once the workflow is gone")
}
