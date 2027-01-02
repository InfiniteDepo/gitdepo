// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blobRepo is a repository as gitrepo sees it: on the tests' share, or on disk at path with share "".
type blobRepo struct{ share, folder, path string }

func (r blobRepo) RepoPath() string                  { return r.path }
func (r blobRepo) WikiPath() string                  { return "" }
func (r blobRepo) StorageLocation() (string, string) { return r.share, r.folder }

// routeBlobShare makes the tests' share one with Git pods, as gitrepo.SetDefaultBranch asks.
func routeBlobShare(t *testing.T) {
	t.Cleanup(test.MockVariableValue(&setting.GitPods.Enabled, true))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true}))
}

// headOf is the default branch that pod i+1 (0: any) advertises for remote.
func (b *blobPods) headOf(remote string, i int) string {
	b.t.Helper()
	b.only.Store(int64(i))
	out := runGit(b.t, "", "ls-remote", "--symref", remote, "HEAD")
	ref, _, _ := strings.Cut(strings.TrimPrefix(out, "ref: refs/heads/"), "\t")
	return ref
}

// checkedOut is the branch a clone through pod i+1 checks out.
func (b *blobPods) checkedOut(remote string, i int) string {
	b.t.Helper()
	b.only.Store(int64(i))
	return runGit(b.t, b.clone(remote), "rev-parse", "--abbrev-ref", "HEAD")
}

// The default branch changed through pod 1 is what a clone from either pod checks out, whether the pod had a copy or
// not, also for a branch pushed only afterwards. A repository that isn't in blob storage changes on disk, as before.
func TestBlobPodsDefaultBranch(t *testing.T) {
	b := newBlobPods(t, 2)
	routeBlobShare(t)
	remote := b.repo("7.git")
	b.only.Store(1)
	w := b.clone(remote)
	commitFile(t, w, "README.md", "hello")
	runGit(t, w, "push", "-q", "origin", "HEAD:main", "HEAD:dev")
	require.Equal(t, "main", b.checkedOut(remote, 2), "pod 2 has a copy too")

	b.only.Store(1)
	require.NoError(t, gitrepo.SetDefaultBranch(t.Context(), blobRepo{b.share, "7.git", ""}, "dev"))
	assert.Equal(t, "dev", b.checkedOut(remote, 1))
	assert.Equal(t, "dev", b.checkedOut(remote, 2))

	t.Run("branch that doesn't exist yet, pod without a copy", func(t *testing.T) {
		remote := b.repo("8.git")
		b.only.Store(1)
		w := b.clone(remote)
		commitFile(t, w, "README.md", "hello")
		runGit(t, w, "push", "-q", "origin", "HEAD:main")
		require.NoError(t, gitrepo.SetDefaultBranch(t.Context(), blobRepo{b.share, "8.git", ""}, "next"))
		runGit(t, w, "push", "-q", "origin", "HEAD:next")
		assert.Equal(t, "next", b.checkedOut(remote, 2))
		assert.Equal(t, "next", b.checkedOut(remote, 1))
	})
	t.Run("not in blob storage", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "repo.git")
		runGit(t, "", "init", "-q", "--bare", dir)
		require.NoError(t, gitrepo.SetDefaultBranch(t.Context(), blobRepo{"", "org/repo.git", dir}, "other"))
		assert.Equal(t, "refs/heads/other", runGit(t, dir, "symbolic-ref", "HEAD"))
	})
	b.checkCopies()
}

// 8 clients push to main through both pods while the default branch changes 20 times: every push and every change
// is kept.
func TestBlobPodsDefaultBranchWithPushes(t *testing.T) {
	t.Parallel()
	const agents, rounds, changes = 8, 3, 20
	b := newBlobPods(t, 2)
	remote := b.repo("7.git")
	seed := b.clone(remote)
	commitFile(t, seed, "README.md", "hello")
	refspecs := []string{"HEAD:main"}
	for i := range changes {
		refspecs = append(refspecs, fmt.Sprintf("HEAD:b%d", i))
	}
	runGit(t, seed, append([]string{"push", "-q", "origin"}, refspecs...)...)

	var stored, retries atomic.Int64
	var wg sync.WaitGroup
	defer wg.Wait()
	for i := range agents {
		dir := b.clone(remote)
		wg.Go(func() { assert.NoError(t, agent(dir, i, rounds, &stored, &retries)) })
	}
	for i := range changes {
		branch := fmt.Sprintf("b%d", i)
		require.NoError(t, gitpod.SetHead(t.Context(), b.share, "7.git", branch))
		assert.Equal(t, branch, b.headOf(remote, 0), "stored once SetHead returned")
	}
	wg.Wait()

	for i := range b.pods {
		assert.Equal(t, fmt.Sprintf("b%d", changes-1), b.headOf(remote, i+1))
		b.only.Store(int64(i + 1))
		w := b.clone(remote)
		runGit(t, w, "checkout", "-q", "main")
		assert.Equal(t, fmt.Sprint(1+agents*rounds), runGit(t, w, "rev-list", "--count", "HEAD"))
		for a := range agents {
			for round := range rounds {
				assert.FileExists(t, filepath.Join(w, fmt.Sprintf("agent%d-%d", a, round)))
			}
		}
	}
	b.checkCopies()
}

// A change whose storage answer is lost is stored once; one the storage refuses, or whose pod is killed before the
// write, changes nothing and is an error; one whose pod is killed after the write is stored, and not an error.
func TestBlobPodsDefaultBranchFailures(t *testing.T) {
	setup := func(t *testing.T) (*blobPods, string) {
		b := newBlobPods(t, 2)
		remote := b.repo("7.git")
		b.only.Store(1)
		w := b.clone(remote)
		commitFile(t, w, "README.md", "hello")
		runGit(t, w, "push", "-q", "origin", "HEAD:main", "HEAD:dev")
		require.Equal(t, "main", b.checkedOut(remote, 2))
		return b, remote
	}
	t.Run("storage answer lost after the write", func(t *testing.T) {
		t.Parallel()
		b, remote := setup(t)
		b.only.Store(1)
		b.hook.Store(&storageHook{match: uploadOf("/state.json")})
		require.NoError(t, gitpod.SetHead(t.Context(), b.share, "7.git", "dev"))
		require.Nil(t, b.hook.Load())
		assert.Equal(t, "dev", b.checkedOut(remote, 1))
		assert.Equal(t, "dev", b.checkedOut(remote, 2))
		b.checkCopies()
	})
	t.Run("storage fails", func(t *testing.T) {
		t.Parallel()
		b, remote := setup(t)
		b.mu.Lock()
		good := b.urls["7.git"]
		b.urls["7.git"] = "http://127.0.0.1:1" + strings.TrimPrefix(good, b.storage.URL)
		b.mu.Unlock()
		err := gitpod.SetHead(t.Context(), b.share, "7.git", "dev")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "sig=")
		assert.NotContains(t, err.Error(), "127.0.0.1:1")
		b.mu.Lock()
		b.urls["7.git"] = good
		b.mu.Unlock()
		assert.Equal(t, "main", b.checkedOut(remote, 1))
		assert.Equal(t, "main", b.checkedOut(remote, 2))
		b.checkCopies()
	})
	t.Run("pod killed before the write", func(t *testing.T) {
		t.Parallel()
		b, remote := setup(t)
		b.only.Store(1)
		b.hook.Store(&storageHook{match: uploadOf("/state.json"), before: b.pods[0].kill})
		require.Error(t, gitpod.SetHead(t.Context(), b.share, "7.git", "dev"), "only the killed pod is asked")
		require.Nil(t, b.hook.Load())
		assert.Equal(t, "main", b.checkedOut(remote, 2))
		b.start(b.pods[0])
		assert.Equal(t, "main", b.checkedOut(remote, 1))
		b.only.Store(1)
		require.NoError(t, gitpod.SetHead(t.Context(), b.share, "7.git", "dev"))
		assert.Equal(t, "dev", b.checkedOut(remote, 2))
		b.checkCopies()
	})
	t.Run("pod killed after the write", func(t *testing.T) {
		t.Parallel()
		b, remote := setup(t)
		b.only.Store(1)
		b.hook.Store(&storageHook{match: uploadOf("/state.json"), after: func() {
			b.pods[0].kill()
			b.only.Store(2) // the next try goes to the other pod, as the Service sends it
		}})
		require.NoError(t, gitpod.SetHead(t.Context(), b.share, "7.git", "dev"), "stored: not an error")
		require.Nil(t, b.hook.Load())
		assert.Equal(t, "dev", b.checkedOut(remote, 2))
		b.start(b.pods[0])
		assert.Equal(t, "dev", b.checkedOut(remote, 1))
		b.checkCopies()
	})
}
