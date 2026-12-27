// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"fmt"
	"slices"
	"testing"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckRequiredWorkflowContent(t *testing.T) {
	const jobs = "jobs:\n  check:\n    runs-on: docker\n    steps:\n"
	const called = "on: workflow_call\n" + jobs
	files := map[string]string{
		"./ok.yml":     called + "      - run: make lint\n",
		"./action.yml": called + "      - uses: ./.forgejo/actions/lint\n",
		"./nested.yml": "on: workflow_call\njobs:\n  inner:\n    uses: ./action.yml\n",
		"./runson.yml": "on: workflow_call\njobs:\n  inner:\n    runs-on: docker\n    uses: ./ok.yml\n",
		"./loop.yml":   "on: workflow_call\njobs:\n  inner:\n    uses: ./loop.yml\n",
		"./broken.yml": "jobs: [\n",
	}
	for i := range maxUnexpandedCallFiles + 1 {
		files[fmt.Sprintf("./chain%d.yml", i)] = fmt.Sprintf("on: workflow_call\njobs:\n  inner:\n    uses: ./chain%d.yml\n", i+1)
	}
	reads := 0
	read := func(path string) ([]byte, error) {
		reads++
		if content, ok := files[path]; ok {
			return []byte(content), nil
		}
		return nil, util.ErrNotExist
	}
	const calls = "on: pull_request\njobs:\n  call:\n    uses: "

	check := func(content string) []string {
		t.Helper()
		called, err := checkRequiredWorkflowContent([]byte(content), read)
		require.NoError(t, err)
		slices.Sort(called)
		return called
	}
	assert.Empty(t, check("on: [pull_request, push]\n"+jobs+"      - uses: actions/checkout@v4\n      - run: make lint\n"))
	assert.Equal(t, []string{"ok.yml"}, check(calls+"./ok.yml\n  again:\n    uses: ./ok.yml\n"))
	assert.Equal(t, 1, reads, "a called file is read once")
	assert.Equal(t, []string{"loop.yml"}, check(calls+"./loop.yml\n"), "a loop ends")
	assert.Empty(t, check(calls+"org/repo/.forgejo/workflows/x.yml@v1\n"))
	files["./sub/../ok.yml"] = files["./ok.yml"]
	files["./outer.yml"] = "on: workflow_call\njobs:\n  inner:\n    uses: ./sub/../ok.yml\n"
	assert.Equal(t, []string{"ok.yml", "outer.yml"}, check(calls+"./outer.yml\n"), "every file read, by its clean path")

	for name, content := range map[string]string{
		"no pull_request":                  "on: push\n" + jobs + "      - run: make lint\n",
		"local action":                     "on: pull_request\n" + jobs + "      - uses: ./.forgejo/actions/lint\n",
		"invalid":                          "on: pull_request\njobs: [\n",
		"local call with runs-on":          "on: pull_request\njobs:\n  call:\n    runs-on: docker\n    uses: ./ok.yml\n",
		"local call with a backslash":      "on: pull_request\njobs:\n  call:\n    uses: .\\ok.yml\n",
		"local action in a called file":    calls + "./action.yml\n",
		"local action two calls down":      calls + "./nested.yml\n",
		"runs-on call in a called file":    calls + "./runson.yml\n",
		"called file missing":              calls + "./missing.yml\n",
		"called file invalid":              calls + "./broken.yml\n",
		"more called files than the bound": calls + "./chain0.yml\n",
	} {
		_, err := checkRequiredWorkflowContent([]byte(content), read)
		require.ErrorIs(t, err, util.ErrInvalidArgument, name)
		assert.Equal(t, RequiredReasonSourceMissing, RequiredWorkflowReason(err), name)
	}
}

func TestRequiredWorkflowPinProtection(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	const path = ".forgejo/workflows/licence.yml"
	protects := func(rule git_model.ProtectedBranch) bool {
		t.Helper()
		rule.RepoID, rule.RuleName = repo.ID, "pinned"
		require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, &rule, git_model.WhitelistOptions{}))
		defer func() { require.NoError(t, git_model.DeleteProtectedBranch(db.DefaultContext, repo, rule.ID, true)) }()
		ok, err := branchProtectsFiles(db.DefaultContext, repo.ID, "pinned", path, "ci/lib.yml")
		require.NoError(t, err)
		return ok
	}
	ok, err := branchProtectsFiles(db.DefaultContext, repo.ID, "pinned", path)
	require.NoError(t, err)
	assert.False(t, ok, "no rule")
	assert.True(t, protects(git_model.ProtectedBranch{RequiredApprovals: 1, DismissStaleApprovals: true}), "no pushes, approvals")
	assert.False(t, protects(git_model.ProtectedBranch{RequiredApprovals: 1}), "approvals that outlive a push")
	assert.True(t, protects(git_model.ProtectedBranch{CanPush: true, EnableWhitelist: true, EnableMergeWhitelist: true}), "allow-lists")
	assert.False(t, protects(git_model.ProtectedBranch{CanPush: true, RequiredApprovals: 1}), "anyone may push")
	assert.False(t, protects(git_model.ProtectedBranch{}), "any writer may merge")
	assert.False(t, protects(git_model.ProtectedBranch{CanPush: true, EnableWhitelist: true}), "any writer may merge, with a push allow-list")
	assert.False(t, protects(git_model.ProtectedBranch{EnableMergeWhitelist: true, UnprotectedFilePatterns: ".forgejo/**"}), "the file is unprotected")
	assert.False(t, protects(git_model.ProtectedBranch{EnableMergeWhitelist: true, UnprotectedFilePatterns: "ci/**"}), "a called file is unprotected")
	assert.True(t, protects(git_model.ProtectedBranch{EnableMergeWhitelist: true, UnprotectedFilePatterns: "docs/**"}), "other files are unprotected")

	// a tag pin needs a tag protection rule that covers the tag
	gitRepo, err := gitrepo.OpenRepository(db.DefaultContext, repo)
	require.NoError(t, err)
	defer gitRepo.Close()
	_, err = resolveRequiredWorkflowCommit(db.DefaultContext, repo.ID, gitRepo, "refs/tags/v1.1", path)
	assert.Equal(t, RequiredReasonSourceUnprotected, RequiredWorkflowReason(err))
	require.NoError(t, git_model.InsertProtectedTag(db.DefaultContext, &git_model.ProtectedTag{RepoID: repo.ID, NamePattern: "v2*"}))
	_, err = resolveRequiredWorkflowCommit(db.DefaultContext, repo.ID, gitRepo, "refs/tags/v1.1", path)
	assert.Equal(t, RequiredReasonSourceUnprotected, RequiredWorkflowReason(err), "a rule for other tags")
	require.NoError(t, git_model.InsertProtectedTag(db.DefaultContext, &git_model.ProtectedTag{RepoID: repo.ID, NamePattern: "v1*"}))
	commit, err := resolveRequiredWorkflowCommit(db.DefaultContext, repo.ID, gitRepo, "refs/tags/v1.1", path)
	require.NoError(t, err)
	assert.NotNil(t, commit)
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
