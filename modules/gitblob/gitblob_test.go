// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitblob

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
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

// A copy follows the state's head, also to a branch that doesn't exist yet.
func TestSetRefsNewHead(t *testing.T) {
	dir, oid := newCopy(t)
	require.NoError(t, setRefs(t.Context(), dir, &state{Head: "refs/heads/next", Refs: map[string]string{"refs/heads/main": oid}}))
	head, err := os.ReadFile(filepath.Join(dir, "HEAD"))
	require.NoError(t, err)
	assert.Equal(t, "ref: refs/heads/next\n", string(head))
}

func TestValidBranch(t *testing.T) {
	for _, name := range []string{"main", "release/1.0", "feature-x", "a.b"} {
		assert.True(t, ValidBranch(name), name)
	}
	for _, name := range []string{"", "-f", "--upload-pack=x", "a\nb", "a b", "../x", "/abs", "a//b", "a..b", ".hidden", "x.lock", "HEAD", "refs/heads/main", "a:b", "a~1", "a@{1}", "x/"} {
		assert.False(t, ValidBranch(name), "%q", name)
	}
	require.Error(t, SetHead(t.Context(), "http://127.0.0.1:1/c?sig=secret", "-f"), "checked before the storage is asked")
}

// A storage error says its status and code, not the storage's address or its answer.
func TestCleanStorageError(t *testing.T) {
	req, err := http.NewRequest(http.MethodPut, "https://account.blob.core.windows.net/repo-7/state.json?sig=secret", nil)
	require.NoError(t, err)
	resp := &http.Response{
		StatusCode: http.StatusPreconditionFailed, Status: "412", Request: req, Header: http.Header{"X-Ms-Error-Code": {"ConditionNotMet"}},
		Body: io.NopCloser(strings.NewReader("<Error>account.blob.core.windows.net</Error>")),
	}
	err = clean(runtime.NewResponseError(resp))
	assert.Equal(t, "blob storage: status 412 ConditionNotMet", err.Error())
	assert.True(t, bloberror.HasCode(err, bloberror.ConditionNotMet))
}
