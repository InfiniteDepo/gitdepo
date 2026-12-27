// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"strconv"
	"strings"
	"testing"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/test"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/builder"
)

// Organization 3 owns repository 3.
func TestSecureFiles(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := auditCtx()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})

	f, created, err := PutSecureFile(ctx, 0, repo.ID, "key.pem", "  deploy key  ", []byte("-----BEGIN KEY-----\nsecret-line\n"), 2)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, "deploy key", f.Description)
	assert.True(t, f.Maskable)
	assert.Nil(t, f.Data, "the content is not handed back")

	stored := unittest.AssertExistsAndLoadBean(t, &ActionSecureFile{ID: f.ID})
	assert.NotContains(t, string(stored.Data), "secret-line", "encrypted at rest")
	content, err := stored.Content()
	require.NoError(t, err)
	assert.Equal(t, "-----BEGIN KEY-----\nsecret-line\n", string(content))
	// the encryption is bound to the row: another row's ciphertext doesn't decrypt
	stored.ID++
	_, err = stored.Content()
	require.Error(t, err)

	_, created, err = PutSecureFile(ctx, 0, repo.ID, "key.pem", "", []byte("bin\x00ary"), 2)
	require.NoError(t, err)
	assert.False(t, created)
	_, _, err = PutSecureFile(ctx, repo.OwnerID, 0, "key.pem", "", []byte("org-key"), 2)
	require.NoError(t, err)
	_, _, err = PutSecureFile(ctx, repo.OwnerID, 0, "other.txt", "", []byte("org-text\r\n"), 2)
	require.NoError(t, err)

	// both levels at once are refused, as are bad names
	_, _, err = PutSecureFile(ctx, repo.OwnerID, repo.ID, "x", "", []byte("x"), 2)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	for _, name := range []string{"", ".env", "a/b", "a b", strings.Repeat("a", 101)} {
		_, _, err = PutSecureFile(ctx, 0, repo.ID, name, "", []byte("x"), 2)
		require.ErrorIs(t, err, ErrSecureFileInvalidName, name)
	}

	// the repository's file wins over its owner's
	f, err = GetSecureFileForRepo(ctx, repo, "key.pem")
	require.NoError(t, err)
	content, err = f.Content()
	require.NoError(t, err)
	assert.Equal(t, "bin\x00ary", string(content))
	f, err = GetSecureFileForRepo(ctx, repo, "other.txt")
	require.NoError(t, err)
	assert.Equal(t, repo.OwnerID, f.OwnerID)
	other := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1}) // of user 2
	_, err = GetSecureFileForRepo(ctx, other, "other.txt")
	require.ErrorIs(t, err, ErrSecureFileNotFound)

	// masks: the text files only (the repository's key.pem is binary now), without the owner's key.pem, which the
	// repository's shadows
	masks, ids, skipped, err := SecureFileMasks(ctx, repo)
	require.NoError(t, err)
	orgText := unittest.AssertExistsAndLoadBean(t, &ActionSecureFile{OwnerID: repo.OwnerID, Name: "other.txt"})
	assert.Equal(t, map[string]string{SecureFileMaskPrefix + strconv.FormatInt(orgText.ID, 10): "org-text"}, masks)
	assert.Equal(t, []int64{orgText.ID}, ids)
	assert.Empty(t, skipped)
	// over the budget a file is skipped
	defer test.MockVariableValue(&SecureFileMaskBudget, orgText.Size-1)()
	masks, ids, skipped, err = SecureFileMasks(ctx, repo)
	require.NoError(t, err)
	assert.Empty(t, masks)
	assert.Empty(t, ids)
	assert.Equal(t, []int64{orgText.ID}, skipped)

	files, count, err := FindSecureFiles(ctx, repo.OwnerID, 0, db.ListOptions{})
	require.NoError(t, err)
	assert.EqualValues(t, 2, count)
	assert.Equal(t, "key.pem", files[0].Name)
	assert.Nil(t, files[0].Data)

	require.NoError(t, DeleteSecureFile(ctx, 0, repo.ID, "key.pem"))
	require.ErrorIs(t, DeleteSecureFile(ctx, 0, repo.ID, "key.pem"), util.ErrNotExist)
}

// A replace or a delete that finds the file gone after it read it (a delete that committed in between; the hook runs
// in the same transaction, which the failure rolls back) never reports success for a row that is not there.
func TestSecureFileRaces(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := auditCtx()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
	gone := func(ctx context.Context, f *ActionSecureFile) {
		_, err := db.DeleteByID[ActionSecureFile](ctx, f.ID)
		require.NoError(t, err)
	}

	t.Run("replace", func(t *testing.T) {
		_, _, err := PutSecureFile(ctx, 0, repo.ID, "race.txt", "", []byte("first"), 2)
		require.NoError(t, err)
		restore := test.MockVariableValue(&secureFileBeforeWrite, gone)
		_, _, err = PutSecureFile(ctx, 0, repo.ID, "race.txt", "", []byte("second"), 2)
		restore()
		require.ErrorIs(t, err, ErrSecureFileNotFound)
		content, err := unittest.AssertExistsAndLoadBean(t, &ActionSecureFile{RepoID: repo.ID, Name: "race.txt"}).Content()
		require.NoError(t, err)
		assert.Equal(t, "first", string(content))
	})

	t.Run("delete", func(t *testing.T) {
		_, _, err := PutSecureFile(ctx, 0, repo.ID, "race.txt", "", []byte("first"), 2)
		require.NoError(t, err)
		since := auditMax(t)
		defer test.MockVariableValue(&secureFileBeforeWrite, gone)()
		require.ErrorIs(t, DeleteSecureFile(ctx, 0, repo.ID, "race.txt"), ErrSecureFileNotFound)
		// nothing was deleted by this call: no entry
		unittest.AssertExistsAndLoadBean(t, &ActionSecureFile{RepoID: repo.ID, Name: "race.txt"})
		assert.Zero(t, unittest.GetCount(t, &audit_model.Entry{}, builder.Gt{"id": since}))
	})
}
