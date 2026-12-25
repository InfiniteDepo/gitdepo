// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"testing"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequiredWorkflowValidate(t *testing.T) {
	ok := func() *RequiredWorkflow {
		return &RequiredWorkflow{Name: "Licence check", Path: ".forgejo/workflows/licence.yml", Ref: "main"}
	}
	require.NoError(t, ok().Validate())
	for name, change := range map[string]func(*RequiredWorkflow){
		"glob in name":        func(rw *RequiredWorkflow) { rw.Name = "lic*" },
		"slash in name":       func(rw *RequiredWorkflow) { rw.Name = "a / b" },
		"empty name":          func(rw *RequiredWorkflow) { rw.Name = "" },
		"absolute path":       func(rw *RequiredWorkflow) { rw.Path = "/.forgejo/workflows/a.yml" },
		"parent path":         func(rw *RequiredWorkflow) { rw.Path = "../a.yml" },
		"unclean path":        func(rw *RequiredWorkflow) { rw.Path = ".forgejo//workflows/a.yml" },
		"not yaml":            func(rw *RequiredWorkflow) { rw.Path = ".forgejo/workflows/a.txt" },
		"option ref":          func(rw *RequiredWorkflow) { rw.Ref = "--all" },
		"full ref name":       func(rw *RequiredWorkflow) { rw.Ref = "refs/heads/main" },
		"revision expression": func(rw *RequiredWorkflow) { rw.Ref = "main~1" },
		"no selected repo":    func(rw *RequiredWorkflow) { rw.TargetType = RequiredWorkflowTargetSelected },
		"no pattern":          func(rw *RequiredWorkflow) { rw.TargetType = RequiredWorkflowTargetPattern },
		"bad pattern":         func(rw *RequiredWorkflow) { rw.TargetType, rw.TargetPattern = RequiredWorkflowTargetPattern, "[" },
		"bad branch":          func(rw *RequiredWorkflow) { rw.BranchPatterns = []string{"["} },
		"unknown target":      func(rw *RequiredWorkflow) { rw.TargetType = 9 },
	} {
		rw := ok()
		change(rw)
		require.ErrorIs(t, rw.Validate(), util.ErrInvalidArgument, name)
	}
	assert.True(t, IsFullCommitID("0123456789abcdef0123456789abcdef01234567"))
	assert.False(t, IsFullCommitID("0123456"))
}

func TestRequiredWorkflowAppliesTo(t *testing.T) {
	api := &repo_model.Repository{ID: 10, OwnerID: 3, LowerName: "api-server"}
	web := &repo_model.Repository{ID: 11, OwnerID: 3, LowerName: "web"}
	foreign := &repo_model.Repository{ID: 12, OwnerID: 2, LowerName: "api-server"}

	all := &RequiredWorkflow{OwnerID: 3}
	assert.True(t, all.AppliesTo(api, "main"))
	assert.True(t, all.AppliesTo(web, "feature"))
	assert.False(t, all.AppliesTo(foreign, "main"), "another owner's repository")

	selected := &RequiredWorkflow{OwnerID: 3, TargetType: RequiredWorkflowTargetSelected, TargetRepoIDs: []int64{11}}
	assert.False(t, selected.AppliesTo(api, "main"))
	assert.True(t, selected.AppliesTo(web, "main"))

	pattern := &RequiredWorkflow{OwnerID: 3, TargetType: RequiredWorkflowTargetPattern, TargetPattern: "API-*"}
	assert.True(t, pattern.AppliesTo(api, "main"), "the pattern ignores case like repository names")
	assert.False(t, pattern.AppliesTo(web, "main"))
	assert.False(t, pattern.AppliesTo(foreign, "main"))

	branches := &RequiredWorkflow{OwnerID: 3, BranchPatterns: []string{"main", "release/*"}}
	assert.True(t, branches.AppliesTo(api, "main"))
	assert.True(t, branches.AppliesTo(api, "release/1.0"))
	assert.False(t, branches.AppliesTo(api, "feature"))
	assert.False(t, branches.AppliesTo(api, "mainline"), "patterns match the whole name")

	instance := &RequiredWorkflow{OwnerID: 0, TargetType: RequiredWorkflowTargetPattern, TargetPattern: "api-*"}
	assert.True(t, instance.AppliesTo(api, "main"))
	assert.True(t, instance.AppliesTo(foreign, "main"), "instance-wide ones apply to every owner")
}

func TestRequiredWorkflowCRUD(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := auditCtx()
	repo3 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})

	since := auditMax(t)
	rw := &RequiredWorkflow{OwnerID: 3, Name: "Licence", RepoID: 3, Path: ".forgejo/workflows/licence.yml", Ref: "main", BranchPatterns: []string{"main"}}
	require.NoError(t, InsertRequiredWorkflow(ctx, rw))
	require.ErrorIs(t, InsertRequiredWorkflow(ctx, &RequiredWorkflow{OwnerID: 3, Name: "Licence", RepoID: 3, Path: "a.yml", Ref: "main"}), util.ErrAlreadyExist)
	instance := &RequiredWorkflow{OwnerID: 0, Name: "Licence", RepoID: 3, Path: "a.yml", Ref: "main"}
	require.NoError(t, InsertRequiredWorkflow(ctx, instance), "names are unique per owner")

	entries := auditEntries(t, since)
	require.Len(t, entries, 2)
	assert.Equal(t, "org.actions_required_workflow.created", entries[0].Action)
	assert.Equal(t, ".forgejo/workflows/licence.yml", entryData(t, entries[0])["path"])
	assert.Equal(t, "admin.actions_required_workflow.created", entries[1].Action)

	matched, err := MatchRequiredWorkflows(db.DefaultContext, repo3, "main")
	require.NoError(t, err)
	assert.Len(t, matched, 2, "the organization's and the instance-wide one")
	matched, err = MatchRequiredWorkflows(db.DefaultContext, repo3, "feature")
	require.NoError(t, err)
	require.Len(t, matched, 1)
	assert.Equal(t, instance.ID, matched[0].ID)

	list, err := FindRequiredWorkflows(db.DefaultContext, 3)
	require.NoError(t, err)
	require.Len(t, list, 1)

	require.ErrorIs(t, DeleteRequiredWorkflow(ctx, 2, rw.ID), util.ErrNotExist, "another owner's id")
	since = auditMax(t)
	require.NoError(t, DeleteRequiredWorkflow(ctx, 3, rw.ID))
	require.NoError(t, DeleteRequiredWorkflow(ctx, 0, instance.ID))
	entries = auditEntries(t, since)
	require.Len(t, entries, 2)
	assert.Equal(t, "org.actions_required_workflow.deleted", entries[0].Action)
	assert.Equal(t, "admin.actions_required_workflow.deleted", entries[1].Action)
	require.ErrorIs(t, DeleteRequiredWorkflow(ctx, 3, rw.ID), util.ErrNotExist)

	for i := range MaxRequiredWorkflows {
		require.NoError(t, InsertRequiredWorkflow(ctx, &RequiredWorkflow{OwnerID: 3, Name: "w" + string(rune('a'+i)), RepoID: 3, Path: "a.yml", Ref: "main"}))
	}
	require.ErrorIs(t, InsertRequiredWorkflow(ctx, &RequiredWorkflow{OwnerID: 3, Name: "one more", RepoID: 3, Path: "a.yml", Ref: "main"}), util.ErrInvalidArgument)
}
