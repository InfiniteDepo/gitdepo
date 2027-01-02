// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git_test

import (
	"testing"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRefCommitID(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	const head = "65f1bf27bc3bf70f64657658635e66094edbcb4d"

	assert.Equal(t, head, git_model.BranchCommitID(t.Context(), repo, "master"))
	assert.Empty(t, git_model.BranchCommitID(t.Context(), repo, "foo"), "a deleted branch")
	assert.Empty(t, git_model.BranchCommitID(t.Context(), repo, "none"))
	assert.Empty(t, git_model.BranchCommitID(t.Context(), repo, "MASTER"), "names are compared as git does")

	assert.Equal(t, head, git_model.TagCommitID(t.Context(), repo, "v1.1"))
	assert.Empty(t, git_model.TagCommitID(t.Context(), repo, "V1.1"), "names are compared as git does")
	assert.Empty(t, git_model.TagCommitID(t.Context(), repo, "draft-release"), "a draft may have no tag yet")
	assert.Empty(t, git_model.TagCommitID(t.Context(), repo, "none"))

	// a row without a full commit ID is as good as none: only git knows
	for _, id := range []string{"", head[:12], "refs/heads/master", "--output=x"} {
		_, err := db.GetEngine(t.Context()).Exec("UPDATE branch SET commit_id = ? WHERE repo_id = 1 AND name = 'master'", id)
		require.NoError(t, err)
		_, err = db.GetEngine(t.Context()).Exec("UPDATE `release` SET sha1 = ? WHERE repo_id = 1 AND tag_name = 'v1.1'", id)
		require.NoError(t, err)
		assert.Empty(t, git_model.BranchCommitID(t.Context(), repo, "master"), id)
		assert.Empty(t, git_model.TagCommitID(t.Context(), repo, "v1.1"), id)
	}
}
