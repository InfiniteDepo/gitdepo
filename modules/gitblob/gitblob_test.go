// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitblob

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "gitblob-git-home")
	if err != nil {
		panic(err)
	}
	setting.Git.HomePath = home
	if err := git.InitFull(context.Background()); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(home)
	os.Exit(code)
}

// newCopy is a bare copy with one commit on main, and returns the commit.
func newCopy(t *testing.T) (dir, oid string) {
	dir = filepath.Join(t.TempDir(), "1.git")
	require.NoError(t, git.InitRepository(t.Context(), dir, true, git.Sha1ObjectFormat.Name()))
	tree, _, err := git.NewCommand(t.Context(), "mktree").RunStdString(&git.RunOpts{Dir: dir, Stdin: strings.NewReader("")})
	require.NoError(t, err)
	out, _, err := git.NewCommand(t.Context(), "-c", "user.name=a", "-c", "user.email=a@example.com", "commit-tree", "-m", "first").
		AddDynamicArguments(tree[:len(tree)-1]).RunStdString(&git.RunOpts{Dir: dir})
	require.NoError(t, err)
	return dir, out[:len(out)-1]
}

// The request's end doesn't stop setRefs: a killed update-ref would leave lock files that fail every later request.
func TestSetRefsOutlivesTheRequest(t *testing.T) {
	dir, oid := newCopy(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, setRefs(ctx, dir, &state{Head: "refs/heads/main", Refs: map[string]string{"refs/heads/main": oid, "refs/tags/v1": oid}}))
	refs, err := localRefs(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"refs/heads/main": oid, "refs/tags/v1": oid}, refs)
	locks, _ := filepath.Glob(filepath.Join(dir, "refs", "*", "*.lock"))
	assert.Empty(t, locks)
}

// A push to the default branch holds HEAD's lock while it is stored: bringing the copy up to a state with the same
// HEAD doesn't wait for it, and a HEAD that did change is an errSetRefs, which Open waits out.
func TestSetRefsHeadLocked(t *testing.T) {
	dir, oid := newCopy(t)
	st := &state{Head: "refs/heads/main", Refs: map[string]string{"refs/heads/main": oid}}
	require.NoError(t, setRefs(t.Context(), dir, st))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "HEAD.lock"), nil, 0o600))
	st.Refs["refs/heads/other"] = oid
	require.NoError(t, setRefs(t.Context(), dir, st))
	st.Head = "refs/heads/other"
	require.ErrorIs(t, setRefs(t.Context(), dir, st), errSetRefs)
}
