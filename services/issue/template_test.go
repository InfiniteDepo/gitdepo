// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package issue

import (
	"context"
	"testing"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsTemplateDirFile(t *testing.T) {
	assert.True(t, IsTemplateDirFile(".forgejo/ISSUE_TEMPLATE/bug.yaml"))
	assert.True(t, IsTemplateDirFile("ISSUE_TEMPLATE/bug.md"))
	assert.False(t, IsTemplateDirFile(".forgejo/ISSUE_TEMPLATE/../secret.md"))
	assert.False(t, IsTemplateDirFile(".forgejo/ISSUE_TEMPLATE/sub/bug.md"))
	assert.False(t, IsTemplateDirFile("README.md"))
	assert.False(t, IsTemplateDirFile(".forgejo/ISSUE_TEMPLATE/bug.txt"))
	assert.False(t, IsTemplateDirFile(".forgejo/ISSUE_TEMPLATE.md"))
	assert.False(t, IsTemplateDirFile(""))
}

func TestPullRequestTemplateLock(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := audit_model.WithSystem(t.Context(), "test")
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

	entries := func() []*audit_model.Entry {
		var rows []*audit_model.Entry
		require.NoError(t, db.GetEngine(ctx).Where("action = ?", "org.pull_request_template_lock.changed").OrderBy("id").Find(&rows))
		return rows
	}

	locked, err := PullRequestTemplateLocked(ctx, org.ID)
	require.NoError(t, err)
	assert.False(t, locked, "off by default")

	require.NoError(t, SetPullRequestTemplateLocked(ctx, org, true))
	locked, err = PullRequestTemplateLocked(ctx, org.ID)
	require.NoError(t, err)
	assert.True(t, locked)
	require.NoError(t, SetPullRequestTemplateLocked(ctx, org, true), "no change")
	require.NoError(t, SetPullRequestTemplateLocked(ctx, org, false))
	locked, err = PullRequestTemplateLocked(ctx, org.ID)
	require.NoError(t, err)
	assert.False(t, locked)

	rows := entries()
	require.Len(t, rows, 2, "only changes are recorded")
	assert.Equal(t, org.ID, rows[0].OwnerID)
	assert.JSONEq(t, `{"before":{"locked":false},"after":{"locked":true}}`, rows[0].Data)
	assert.JSONEq(t, `{"before":{"locked":true},"after":{"locked":false}}`, rows[1].Data)

	require.ErrorIs(t, SetPullRequestTemplateLocked(ctx, user, true), util.ErrInvalidArgument, "only organizations")
	assert.Len(t, entries(), 2)
}

func TestPullRequestTemplateCommitLockedWithoutOrgTemplate(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := audit_model.WithSystem(t.Context(), "test")
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3}) // org3/repo3, no org3/.forgejo
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: repo.OwnerID})
	require.NoError(t, SetPullRequestTemplateLocked(ctx, org, true))
	gitRepo, err := gitrepo.OpenRepository(ctx, repo)
	require.NoError(t, err)
	defer gitRepo.Close()

	// the organization has no pull request template, so the lock leaves the repository's own files in use
	files, own := PullRequestTemplateSource(ctx, repo, gitRepo, "README.md")
	require.NotNil(t, files)
	assert.True(t, own)
	assert.False(t, files.HasPullRequestTemplate())
	assert.True(t, files.Has("README.md"), "the file asked for on top")
	assert.False(t, files.Has("LICENSE"), "no other file of the repository")

	files, _ = PullRequestTemplateSource(ctx, repo, gitRepo, "")
	assert.Nil(t, files, "no template anywhere")
}

func TestPullRequestTemplateCommitFailsClosed(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
	gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
	require.NoError(t, err)
	defer gitRepo.Close()

	ctx, cancel := context.WithCancel(t.Context())
	cancel() // the setting can't be read
	_, err = PullRequestTemplateLocked(ctx, repo.OwnerID)
	require.Error(t, err)
	files, _ := PullRequestTemplateSource(ctx, repo, gitRepo, "README.md")
	assert.Nil(t, files, "no template while the lock is unknown, not the repository's own")
}
