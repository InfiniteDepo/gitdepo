// Copyright 2020 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package archiver

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	unittest.MainTest(m)
}

func TestArchive_Basic(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())

	ctx, _ := contexttest.MockContext(t, "user27/repo49")
	firstCommit, secondCommit := "51f84af23134", "aacbdfe9e1c4"

	contexttest.LoadRepo(t, ctx, 49)
	contexttest.LoadGitRepo(t, ctx)
	defer ctx.Repo.GitRepo.Close()

	bogusReq, err := NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, firstCommit, git.ZIP)
	require.NoError(t, err)
	assert.NotNil(t, bogusReq)
	assert.Equal(t, firstCommit+".zip", bogusReq.GetArchiveName())

	// Check a series of bogus requests.
	// Step 1, valid commit with a bad extension.
	bogusReq, err = NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, firstCommit, 100)
	require.Error(t, err)
	assert.Nil(t, bogusReq)

	// Step 2, missing commit.
	bogusReq, err = NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, "dbffff", git.ZIP)
	require.Error(t, err)
	assert.Nil(t, bogusReq)

	// Step 3, doesn't look like branch/tag/commit.
	bogusReq, err = NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, "db", git.ZIP)
	require.Error(t, err)
	assert.Nil(t, bogusReq)

	bogusReq, err = NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, "master", git.ZIP)
	require.NoError(t, err)
	assert.NotNil(t, bogusReq)
	assert.Equal(t, "master.zip", bogusReq.GetArchiveName())

	bogusReq, err = NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, "test/archive", git.ZIP)
	require.NoError(t, err)
	assert.NotNil(t, bogusReq)
	assert.Equal(t, "test-archive.zip", bogusReq.GetArchiveName())

	// Now two valid requests, firstCommit with valid extensions.
	zipReq, err := NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, firstCommit, git.ZIP)
	require.NoError(t, err)
	assert.NotNil(t, zipReq)

	tgzReq, err := NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, firstCommit, git.TARGZ)
	require.NoError(t, err)
	assert.NotNil(t, tgzReq)

	secondReq, err := NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, secondCommit, git.ZIP)
	require.NoError(t, err)
	assert.NotNil(t, secondReq)

	inFlight := make([]*ArchiveRequest, 3)
	inFlight[0] = zipReq
	inFlight[1] = tgzReq
	inFlight[2] = secondReq

	doArchive(db.DefaultContext, zipReq)
	doArchive(db.DefaultContext, tgzReq)
	doArchive(db.DefaultContext, secondReq)

	// Make sure sending an unprocessed request through doesn't affect the queue
	// count.
	doArchive(db.DefaultContext, zipReq)

	// Sleep two seconds to make sure the queue doesn't change.
	time.Sleep(2 * time.Second)

	zipReq2, err := NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, firstCommit, git.ZIP)
	require.NoError(t, err)
	// This zipReq should match what's sitting in the queue, as we haven't
	// let it release yet.  From the consumer's point of view, this looks like
	// a long-running archive task.
	assert.Equal(t, zipReq, zipReq2)

	// We still have the other three stalled at completion, waiting to remove
	// from archiveInProgress.  Try to submit this new one before its
	// predecessor has cleared out of the queue.
	doArchive(db.DefaultContext, zipReq2)

	// Now we'll submit a request and TimedWaitForCompletion twice, before and
	// after we release it.  We should trigger both the timeout and non-timeout
	// cases.
	timedReq, err := NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, secondCommit, git.TARGZ)
	require.NoError(t, err)
	assert.NotNil(t, timedReq)
	doArchive(db.DefaultContext, timedReq)

	zipReq2, err = NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, firstCommit, git.ZIP)
	require.NoError(t, err)
	// Now, we're guaranteed to have released the original zipReq from the queue.
	// Ensure that we don't get handed back the released entry somehow, but they
	// should remain functionally equivalent in all fields.  The exception here
	// is zipReq.cchan, which will be non-nil because it's a completed request.
	// It's fine to go ahead and set it to nil now.

	assert.Equal(t, zipReq, zipReq2)
	assert.NotSame(t, zipReq, zipReq2)

	// Same commit, different compression formats should have different names.
	// Ideally, the extension would match what we originally requested.
	assert.NotEqual(t, zipReq.GetArchiveName(), tgzReq.GetArchiveName())
	assert.NotEqual(t, zipReq.GetArchiveName(), secondReq.GetArchiveName())
}

// An archive left "generating" by a process that died is generated again by the next request once it is stale; of
// the processes that read the stale row, only one takes it over.
func TestArchiveStaleGeneratingTakeover(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, "user27/repo49")
	contexttest.LoadRepo(t, ctx, 49)
	contexttest.LoadGitRepo(t, ctx)
	defer ctx.Repo.GitRepo.Close()

	req, err := NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, "51f84af23134", git.TARGZ)
	require.NoError(t, err)
	row := &repo_model.RepoArchiver{RepoID: req.RepoID, Type: req.Type, CommitID: req.CommitID, Status: repo_model.ArchiverGenerating}
	require.NoError(t, db.Insert(db.DefaultContext, row)) // the process generating it dies here

	// still fresh: another process leaves it alone
	got, err := doArchive(db.DefaultContext, req)
	require.NoError(t, err)
	assert.Nil(t, got)
	row = unittest.AssertExistsAndLoadBean(t, &repo_model.RepoArchiver{ID: row.ID})
	assert.EqualValues(t, repo_model.ArchiverGenerating, row.Status)

	// stale: two processes read the row, one takes it over
	_, err = db.GetEngine(db.DefaultContext).Exec("UPDATE repo_archiver SET created_unix = ? WHERE id = ?", timeutil.TimeStampNow().AddDuration(-2*staleGeneratingAfter), row.ID)
	require.NoError(t, err)
	first := unittest.AssertExistsAndLoadBean(t, &repo_model.RepoArchiver{ID: row.ID})
	second := *first
	staleBefore := timeutil.TimeStampNow().AddDuration(-staleGeneratingAfter)
	took, err := repo_model.TakeOverStaleRepoArchiver(db.DefaultContext, first, staleBefore)
	require.NoError(t, err)
	assert.True(t, took)
	took, err = repo_model.TakeOverStaleRepoArchiver(db.DefaultContext, &second, staleBefore)
	require.NoError(t, err)
	assert.False(t, took, "the other one lost")
	took, err = repo_model.TakeOverStaleRepoArchiver(db.DefaultContext, first, staleBefore)
	require.NoError(t, err)
	assert.False(t, took, "fresh again after the takeover")

	// the next request after it went stale again generates it
	_, err = db.GetEngine(db.DefaultContext).Exec("UPDATE repo_archiver SET created_unix = ? WHERE id = ?", timeutil.TimeStampNow().AddDuration(-2*staleGeneratingAfter), row.ID)
	require.NoError(t, err)
	got, err = doArchive(db.DefaultContext, req)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.EqualValues(t, repo_model.ArchiverReady, got.Status)
	row = unittest.AssertExistsAndLoadBean(t, &repo_model.RepoArchiver{ID: row.ID})
	assert.EqualValues(t, repo_model.ArchiverReady, row.Status)
	_, err = storage.RepoArchives.Stat(row.RelativePath())
	require.NoError(t, err)
}

// A build for a repository on a routed project share runs in its Git pod, which may wake the share only for a
// request with Wake (a signed-in requester); a pod failure while the archive streams stores nothing, and a pod that
// can't take it lets the build run here.
func TestArchiveInGitPod(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, "user27/repo49")
	contexttest.LoadRepo(t, ctx, 49)
	contexttest.LoadGitRepo(t, ctx)
	defer ctx.Repo.GitRepo.Close()
	src := ctx.Repo.Repository.RepoPath()

	root := t.TempDir()
	defer test.MockVariableValue(&setting.RepoStorage.SharesRoot, root)()
	require.NoError(t, os.CopyFS(filepath.Join(root, "p-1", "49.git"), os.DirFS(src)))
	_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE repository SET storage_share = 'p-1', storage_folder = '49.git' WHERE id = 49")
	require.NoError(t, err)
	archives, err := storage.NewLocalStorage(t.Context(), &setting.Storage{Path: t.TempDir()})
	require.NoError(t, err)
	defer test.MockVariableValue(&storage.RepoArchives, archives)()
	defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	var wakes []bool
	defer test.MockVariableValue(&gitpod.Use, func(_ context.Context, _ string, mayWake bool) (bool, func(), error) {
		wakes = append(wakes, mayWake)
		return true, func() {}, nil
	})()
	status := http.StatusOK
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if status != http.StatusOK {
			http.Error(w, "busy", status)
			return
		}
		w.Header().Set("Trailer", "Gitdepo-Git-Error")
		_, _ = w.Write([]byte("partial"))
		w.Header().Set("Gitdepo-Git-Error", "git failed")
	}))
	defer pod.Close()
	defer test.MockVariableValue(&gitpod.Address, func(string) string { return pod.URL })()

	req, err := NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, "51f84af23134", git.ZIP)
	require.NoError(t, err)
	_, err = doArchive(db.DefaultContext, req)
	require.ErrorContains(t, err, "git failed")
	row, err := repo_model.GetRepoArchiver(db.DefaultContext, 49, git.ZIP, req.CommitID)
	require.NoError(t, err)
	assert.EqualValues(t, repo_model.ArchiverGenerating, row.Status)
	_, err = storage.RepoArchives.Stat(row.RelativePath())
	require.ErrorIs(t, err, os.ErrNotExist, "a cut-off archive is never stored")

	status = http.StatusServiceUnavailable
	req, err = NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, "51f84af23134", git.TARGZ)
	require.NoError(t, err)
	req.Wake = true
	got, err := doArchive(db.DefaultContext, req)
	require.NoError(t, err)
	assert.EqualValues(t, repo_model.ArchiverReady, got.Status)
	copied, err := git.OpenRepository(t.Context(), filepath.Join(root, "p-1", "49.git"))
	require.NoError(t, err)
	defer copied.Close()
	var want bytes.Buffer
	require.NoError(t, copied.CreateArchive(t.Context(), git.TARGZ, &want, setting.Repository.PrefixArchiveFiles, req.CommitID))
	f, err := storage.RepoArchives.Open(got.RelativePath())
	require.NoError(t, err)
	stored, err := io.ReadAll(f)
	f.Close()
	require.NoError(t, err)
	assert.Equal(t, want.Bytes(), stored, "built here when the pod is busy")
	assert.Equal(t, []bool{false, true}, wakes, "only a request with Wake may wake the share")
}

// A repository on a share of a kind that isn't in SHARE_KINDS (here a personal share with only project shares
// routed) has no Git pod: its archive is built here, and neither the share's state is asked nor a pod called. With
// the kind on, the same build goes to the pod.
func TestArchiveShareKindNotRouted(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx, _ := contexttest.MockContext(t, "user27/repo49")
	contexttest.LoadRepo(t, ctx, 49)
	contexttest.LoadGitRepo(t, ctx)
	defer ctx.Repo.GitRepo.Close()
	src := ctx.Repo.Repository.RepoPath()

	root := t.TempDir()
	defer test.MockVariableValue(&setting.RepoStorage.SharesRoot, root)()
	require.NoError(t, os.CopyFS(filepath.Join(root, "u-27", "49.git"), os.DirFS(src)))
	_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE repository SET storage_share = 'u-27', storage_folder = '49.git' WHERE id = 49")
	require.NoError(t, err)
	archives, err := storage.NewLocalStorage(t.Context(), &setting.Storage{Path: t.TempDir()})
	require.NoError(t, err)
	defer test.MockVariableValue(&storage.RepoArchives, archives)()
	defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	defer test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true})()
	uses, calls := 0, 0
	defer test.MockVariableValue(&gitpod.Use, func(context.Context, string, bool) (bool, func(), error) {
		uses++
		return true, func() {}, nil
	})()
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer pod.Close()
	defer test.MockVariableValue(&gitpod.Address, func(string) string { return pod.URL })()

	req, err := NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, "51f84af23134", git.ZIP)
	require.NoError(t, err)
	req.Wake = true
	got, err := doArchive(db.DefaultContext, req)
	require.NoError(t, err)
	assert.EqualValues(t, repo_model.ArchiverReady, got.Status)
	assert.Zero(t, uses, "a share of a kind that isn't routed is never asked for its Git pods")
	assert.Zero(t, calls, "nor is a pod called")

	setting.GitPods.ShareKinds[setting.GitPodSharePersonal] = true
	req, err = NewRequest(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, "51f84af23134", git.TARGZ)
	require.NoError(t, err)
	_, err = doArchive(db.DefaultContext, req)
	require.NoError(t, err)
	assert.Equal(t, 1, uses, "with the kind on, the share is asked")
	assert.Equal(t, 1, calls, "and its pod called")
}
