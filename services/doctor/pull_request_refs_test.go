// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckPullRequestRefs(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	repo1 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})        // pull requests 2, 3, 5
	commitsOnPR := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 58}) // pull request 1
	mirror := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 66})      // pull request 1
	_, err := db.GetEngine(t.Context()).ID(mirror.ID).Cols("is_mirror").Update(&repo_model.Repository{IsMirror: true})
	require.NoError(t, err)
	gitOut := func(repo *repo_model.Repository, args ...string) (string, error) {
		out, _, err := git.NewCommand(t.Context()).AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
		return strings.TrimSpace(out), err
	}
	target := func(repo *repo_model.Repository, n string) string {
		out, err := gitOut(repo, "symbolic-ref", "--quiet", "refs/pull-requests/"+n+"/from")
		if err != nil {
			return ""
		}
		return out
	}
	run := func(args ...string) {
		_, err := gitOut(repo1, args...)
		require.NoError(t, err)
	}
	// 2 is linked elsewhere, 5 is a regular ref, 99 has a head but no pull request
	run("symbolic-ref", "refs/pull-requests/2/from", "refs/heads/master")
	run("update-ref", "refs/pull-requests/5/from", "refs/pull/5/head")
	run("update-ref", "refs/pull/99/head", "refs/heads/master")

	missing, regular, err := pullRequestRefs(t.Context(), repo1)
	require.NoError(t, err)
	assert.Equal(t, []int64{2, 3}, missing)
	assert.Equal(t, []int64{5}, regular)

	logger := log.GetManager().GetLogger(log.DEFAULT)
	require.NoError(t, checkPullRequestRefs(t.Context(), logger, false))
	assert.Equal(t, "refs/heads/master", target(repo1, "2"), "without --fix nothing changes")

	// repo1 fails (a ref lock is held), commitsonpr, which comes after it, is still linked
	lock := filepath.Join(repo1.RepoPath(), "refs", "pull-requests", "2", "from.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	require.NoError(t, checkPullRequestRefs(t.Context(), logger, true))
	assert.Equal(t, "refs/pull/1/head", target(commitsOnPR, "1"))
	assert.Equal(t, "refs/heads/master", target(repo1, "2"))

	require.NoError(t, os.Remove(lock))
	require.NoError(t, checkPullRequestRefs(t.Context(), logger, true))
	assert.Equal(t, "refs/pull/2/head", target(repo1, "2"))
	assert.Equal(t, "refs/pull/3/head", target(repo1, "3"))
	assert.Empty(t, target(mirror, "1"), "mirrors are left alone")
	assert.Empty(t, target(repo1, "5"), "a regular ref is left alone")
	assert.Empty(t, target(repo1, "99"), "no pull request")
	_, err = gitOut(repo1, "rev-parse", "--verify", "refs/pull-requests/99/from")
	require.Error(t, err)
}
