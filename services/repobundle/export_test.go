// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repobundle

import (
	"path/filepath"
	"strings"
	"testing"

	"forgejo.org/modules/git"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A ref that moves between reading the refs and writing the bundle: the bundle's own tips are recorded, and a tip
// that is in no bundle refuses the bundle.
func TestSettleRefs(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		stdout, stderr, err := git.NewCommand(t.Context()).AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{
			Dir: dir, Env: []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com"},
		})
		require.NoError(t, err, stderr)
		return strings.TrimSpace(stdout)
	}
	require.NoError(t, git.InitRepository(t.Context(), dir, true, git.Sha1ObjectFormat.Name()))
	tree := run("mktree")
	a := run("commit-tree", tree, "-m", "a")
	b := run("commit-tree", tree, "-p", a, "-m", "b")
	c := run("commit-tree", tree, "-p", b, "-m", "c")
	run("update-ref", "refs/heads/main", b)
	refs, err := readRefs(t.Context(), dir)
	require.NoError(t, err)

	t.Run("a ref moved forward", func(t *testing.T) {
		run("update-ref", "refs/heads/main", c)
		file := filepath.Join(t.TempDir(), "x.bundle")
		empty, err := createBundle(t.Context(), dir, file, refs, []string{a})
		require.NoError(t, err)
		require.False(t, empty)
		got := map[string]string{"refs/heads/main": b}
		require.NoError(t, settleRefs(t.Context(), dir, file, empty, got, []string{a}))
		assert.Equal(t, c, got["refs/heads/main"]) // the tip the bundle holds, not the one read before
	})

	t.Run("a ref moved back to a commit of an earlier bundle", func(t *testing.T) {
		run("update-ref", "refs/heads/main", a)
		file := filepath.Join(t.TempDir(), "x.bundle")
		empty, err := createBundle(t.Context(), dir, file, map[string]string{"refs/heads/main": b}, []string{a})
		require.NoError(t, err)
		require.True(t, empty)
		// recorded b is in no bundle: refused
		require.Error(t, settleRefs(t.Context(), dir, file, empty, map[string]string{"refs/heads/main": b}, []string{a}))
		// recorded a is in the earlier bundle: fine
		require.NoError(t, settleRefs(t.Context(), dir, file, empty, map[string]string{"refs/heads/main": a}, []string{a}))
	})
}
