// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"slices"
	"strings"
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
		return &RequiredWorkflow{Name: "Licence check", Path: ".forgejo/workflows/licence.yml", Ref: "refs/heads/main"}
	}
	require.NoError(t, ok().Validate())
	for _, ref := range []string{"refs/tags/v1", "0123456789abcdef0123456789abcdef01234567"} {
		rw := ok()
		rw.Ref = ref
		require.NoError(t, rw.Validate(), ref)
	}
	for name, change := range map[string]func(*RequiredWorkflow){
		"glob in name":        func(rw *RequiredWorkflow) { rw.Name = "lic*" },
		"slash in name":       func(rw *RequiredWorkflow) { rw.Name = "a / b" },
		"empty name":          func(rw *RequiredWorkflow) { rw.Name = "" },
		"absolute path":       func(rw *RequiredWorkflow) { rw.Path = "/.forgejo/workflows/a.yml" },
		"parent path":         func(rw *RequiredWorkflow) { rw.Path = "../a.yml" },
		"unclean path":        func(rw *RequiredWorkflow) { rw.Path = ".forgejo//workflows/a.yml" },
		"not yaml":            func(rw *RequiredWorkflow) { rw.Path = ".forgejo/workflows/a.txt" },
		"option ref":          func(rw *RequiredWorkflow) { rw.Ref = "refs/heads/--all" },
		"short ref name":      func(rw *RequiredWorkflow) { rw.Ref = "main" },
		"other ref kind":      func(rw *RequiredWorkflow) { rw.Ref = "refs/pull/1/head" },
		"empty branch":        func(rw *RequiredWorkflow) { rw.Ref = "refs/heads/" },
		"revision expression": func(rw *RequiredWorkflow) { rw.Ref = "refs/heads/main~1" },
		"no selected repo":    func(rw *RequiredWorkflow) { rw.TargetType = RequiredWorkflowTargetSelected },
		"no pattern":          func(rw *RequiredWorkflow) { rw.TargetType = RequiredWorkflowTargetPattern },
		"bad pattern":         func(rw *RequiredWorkflow) { rw.TargetType, rw.TargetPattern = RequiredWorkflowTargetPattern, "[" },
		"bad branch":          func(rw *RequiredWorkflow) { rw.BranchPatterns = []string{"["} },
		"unknown target":      func(rw *RequiredWorkflow) { rw.TargetType = 9 },
		"reflog ref":          func(rw *RequiredWorkflow) { rw.Ref = "refs/heads/main@{1}" },
		"range ref":           func(rw *RequiredWorkflow) { rw.Ref = "refs/tags/v1..v2" },
		"control char in ref": func(rw *RequiredWorkflow) { rw.Ref = "refs/heads/ma\x01in" },
		"lock ref":            func(rw *RequiredWorkflow) { rw.Ref = "refs/heads/main.lock" },
		"long path":           func(rw *RequiredWorkflow) { rw.Path = strings.Repeat("a", 252) + ".yml" },
		"long ref":            func(rw *RequiredWorkflow) { rw.Ref = "refs/heads/" + strings.Repeat("a", 250) },
		"long pattern": func(rw *RequiredWorkflow) {
			rw.TargetType, rw.TargetPattern = RequiredWorkflowTargetPattern, strings.Repeat("a", 256)
		},
		"long branch pattern": func(rw *RequiredWorkflow) { rw.BranchPatterns = []string{strings.Repeat("a", 256)} },
		"many branch patterns": func(rw *RequiredWorkflow) {
			rw.BranchPatterns = slices.Repeat([]string{"main"}, MaxRequiredWorkflowBranchPatterns+1)
		},
		"many repositories": func(rw *RequiredWorkflow) {
			rw.TargetType, rw.TargetRepoIDs = RequiredWorkflowTargetSelected, make([]int64, MaxRequiredWorkflowTargetRepos+1)
		},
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
	assert.False(t, instance.AppliesTo(api, "main"), "no instance-wide rows yet")
}

func TestCheckRequiredWorkflowRename(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := auditCtx()
	repo3 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3}) // org3/repo3
	require.NoError(t, InsertRequiredWorkflow(ctx, &RequiredWorkflow{
		OwnerID: 3, Name: "Pattern", RepoID: 3, Path: "a.yml", Ref: "refs/heads/main",
		TargetType: RequiredWorkflowTargetPattern, TargetPattern: "repo3*", BranchPatterns: []string{"main", "release/*"},
	}))

	var refused ErrRequiredWorkflowRename
	require.ErrorAs(t, CheckRequiredWorkflowRename(db.DefaultContext, repo3, "other", "", ""), &refused)
	assert.Equal(t, "Pattern", refused.Name)
	require.ErrorIs(t, CheckRequiredWorkflowRename(db.DefaultContext, repo3, "other", "", ""), util.ErrPermissionDenied)
	require.NoError(t, CheckRequiredWorkflowRename(db.DefaultContext, repo3, "repo3-renamed", "", ""), "still matches")
	require.ErrorAs(t, CheckRequiredWorkflowRename(db.DefaultContext, repo3, "", "main", "trunk"), &refused)
	require.NoError(t, CheckRequiredWorkflowRename(db.DefaultContext, repo3, "", "main", "release/2"), "still matches")
	require.NoError(t, CheckRequiredWorkflowRename(db.DefaultContext, repo3, "", "feature", "other"), "didn't apply before")
	repo5 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5}) // org3/repo5
	require.NoError(t, CheckRequiredWorkflowRename(db.DefaultContext, repo5, "x", "", ""), "doesn't match the pattern")
}

func TestRequiredWorkflowCRUD(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := auditCtx()
	repo3 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})

	since := auditMax(t)
	rw := &RequiredWorkflow{OwnerID: 3, Name: "Licence", RepoID: 3, Path: ".forgejo/workflows/licence.yml", Ref: "refs/heads/main", BranchPatterns: []string{"main"}}
	require.NoError(t, InsertRequiredWorkflow(ctx, rw))
	require.ErrorIs(t, InsertRequiredWorkflow(ctx, &RequiredWorkflow{OwnerID: 3, Name: "Licence", RepoID: 3, Path: "a.yml", Ref: "refs/heads/main"}), util.ErrAlreadyExist)
	require.ErrorIs(t, InsertRequiredWorkflow(ctx, &RequiredWorkflow{OwnerID: 0, Name: "Instance", RepoID: 3, Path: "a.yml", Ref: "refs/heads/main"}), util.ErrInvalidArgument, "no instance-wide rows yet")

	entries := auditEntries(t, since)
	require.Len(t, entries, 1)
	assert.Equal(t, "org.actions_required_workflow.created", entries[0].Action)
	assert.Equal(t, ".forgejo/workflows/licence.yml", entryData(t, entries[0])["path"])

	matched, err := MatchRequiredWorkflows(db.DefaultContext, repo3, "main")
	require.NoError(t, err)
	require.Len(t, matched, 1)
	assert.Equal(t, rw.ID, matched[0].ID)
	matched, err = MatchRequiredWorkflows(db.DefaultContext, repo3, "feature")
	require.NoError(t, err)
	assert.Empty(t, matched)

	list, err := FindRequiredWorkflows(db.DefaultContext, 3)
	require.NoError(t, err)
	require.Len(t, list, 1)

	require.ErrorIs(t, DeleteRequiredWorkflow(ctx, 2, rw.ID), util.ErrNotExist, "another owner's id")
	since = auditMax(t)
	require.NoError(t, DeleteRequiredWorkflow(ctx, 3, rw.ID))
	entries = auditEntries(t, since)
	require.Len(t, entries, 1)
	assert.Equal(t, "org.actions_required_workflow.deleted", entries[0].Action)
	require.ErrorIs(t, DeleteRequiredWorkflow(ctx, 3, rw.ID), util.ErrNotExist)

	for i := range MaxRequiredWorkflows {
		require.NoError(t, InsertRequiredWorkflow(ctx, &RequiredWorkflow{OwnerID: 3, Name: "w" + string(rune('a'+i)), RepoID: 3, Path: "a.yml", Ref: "refs/heads/main"}))
	}
	require.ErrorIs(t, InsertRequiredWorkflow(ctx, &RequiredWorkflow{OwnerID: 3, Name: "one more", RepoID: 3, Path: "a.yml", Ref: "refs/heads/main"}), util.ErrInvalidArgument)
}

func TestRenameRequiredWorkflowRunBase(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	required := &ActionRun{RepoID: 4, OwnerID: 1, Index: 901, WorkflowID: "a.yml", RequiredWorkflowID: 7, RequiredWorkflowBaseBranch: "main", Version: 3}
	otherBase := &ActionRun{RepoID: 4, OwnerID: 1, Index: 902, WorkflowID: "a.yml", RequiredWorkflowID: 7, RequiredWorkflowBaseBranch: "next"}
	otherRepo := &ActionRun{RepoID: 5, OwnerID: 1, Index: 903, WorkflowID: "a.yml", RequiredWorkflowID: 7, RequiredWorkflowBaseBranch: "main"}
	require.NoError(t, db.Insert(db.DefaultContext, required, otherBase, otherRepo))
	_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE action_run SET version = 3 WHERE id = ?", required.ID)
	require.NoError(t, err)

	require.NoError(t, RenameRequiredWorkflowRunBase(db.DefaultContext, 4, "main", "trunk"))
	unittest.AssertExistsAndLoadBean(t, &ActionRun{ID: required.ID, RequiredWorkflowBaseBranch: "trunk", Version: 3})
	unittest.AssertExistsAndLoadBean(t, &ActionRun{ID: otherBase.ID, RequiredWorkflowBaseBranch: "next"})
	unittest.AssertExistsAndLoadBean(t, &ActionRun{ID: otherRepo.ID, RequiredWorkflowBaseBranch: "main"})
}
