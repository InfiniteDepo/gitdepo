// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package doctor

import (
	"testing"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Secret reference grants of a deleted owner, project or repository are orphans; the others stay.
func TestOrphanedSecretReferenceGrants(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	group, err := repo_model.CreateRepoGroup(ctx, org3, "pg", "")
	require.NoError(t, err)
	insert := func(name string, ownerID, groupID, repoID int64) {
		_, err := db.GetEngine(ctx).Insert(&secret_model.ReferenceGrant{
			ConnectionID: 1, Vault: "v", SecretPattern: name, OwnerID: ownerID, GroupID: groupID, RepoID: repoID,
		})
		require.NoError(t, err)
	}
	insert("good-org", 3, 0, 0)
	insert("good-project", 3, group.ID, 0)
	insert("good-repo", 2, 0, 1)
	insert("bad-owner", 999, 0, 0)
	insert("bad-project", 3, 999, 0)
	insert("bad-project-owner", 2, group.ID, 0) // the project belongs to org3
	insert("bad-repo", 2, 0, 999)

	count := func() int64 {
		n, err := db.GetEngine(ctx).Table("secret_reference_grant").Where(orphanedGrantCond).Count()
		require.NoError(t, err)
		return n
	}
	assert.EqualValues(t, 4, count())
	_, err = db.GetEngine(ctx).Table("secret_reference_grant").Where(orphanedGrantCond).Delete()
	require.NoError(t, err)
	assert.EqualValues(t, 0, count())
	var left []string
	require.NoError(t, db.GetEngine(ctx).Table("secret_reference_grant").Cols("secret_pattern").OrderBy("secret_pattern").Find(&left))
	assert.Equal(t, []string{"good-org", "good-project", "good-repo"}, left)
}
