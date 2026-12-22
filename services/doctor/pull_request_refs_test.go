// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package doctor

import (
	"strings"
	"testing"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckPullRequestRefs(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	dir := repo.RepoPath()
	gitOut := func(args ...string) (string, error) {
		out, _, err := git.NewCommand(t.Context()).AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{Dir: dir})
		return strings.TrimSpace(out), err
	}
	// one pull request already linked, one linked elsewhere, the others not at all
	_, err := gitOut("symbolic-ref", "refs/pull-requests/2/from", "refs/pull/2/head")
	require.NoError(t, err)
	_, err = gitOut("symbolic-ref", "refs/pull-requests/3/from", "refs/heads/master")
	require.NoError(t, err)

	missing, err := missingPullRequestRefs(t.Context(), dir)
	require.NoError(t, err)
	require.NotEmpty(t, missing)
	assert.NotContains(t, missing, "2")
	assert.Contains(t, missing, "3")

	logger := log.GetManager().GetLogger(log.DEFAULT)
	require.NoError(t, checkPullRequestRefs(t.Context(), logger, false))
	again, err := missingPullRequestRefs(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, missing, again, "without --fix nothing changes")

	require.NoError(t, checkPullRequestRefs(t.Context(), logger, true))
	again, err = missingPullRequestRefs(t.Context(), dir)
	require.NoError(t, err)
	assert.Empty(t, again)
	for _, n := range append(missing, "2") {
		target, err := gitOut("symbolic-ref", "refs/pull-requests/"+n+"/from")
		require.NoError(t, err)
		assert.Equal(t, "refs/pull/"+n+"/head", target)
	}
}
