// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package backup

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	backup_model "forgejo.org/models/backup"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/globallock/globallocktest"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage/storagetest"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What a newer run uploaded is recorded before the run names the repositories it backed up: retention of an older
// run must leave it alone.
func TestRetentionKeepsObjectsOfNewerRun(t *testing.T) {
	ctx, srv := setup(t)
	f := flaky(t)
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "newer", Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "s3", KeepRuns: 1, Enabled: true})
	require.NoError(t, err)
	runAt(ctx, t, p, 0)

	var newer *backup_model.Object
	f.onSave = func() {
		if newer != nil {
			return
		}
		other := &backup_model.Run{PolicyID: p.ID, Status: backup_model.RunRunning, StartedUnix: timeutil.TimeStampNow()}
		require.NoError(t, backup_model.InsertRun(ctx, other))
		newer = &backup_model.Object{PolicyID: p.ID, RepoID: 1, RunID: other.ID, ChainID: 9999, BundleID: 9999, ObjectKey: "repos/1/chain-9999/full-9999.bundle", Size: 1}
		_, err := f.TieredStorage.SaveTier(key(p, newer.ObjectKey), strings.NewReader("x"), 1, "")
		require.NoError(t, err)
		require.NoError(t, backup_model.InsertObject(ctx, newer))
	}
	run := runAt(ctx, t, p, 1)
	require.Equal(t, backup_model.RunSucceeded, run.Status)
	require.NotNil(t, newer)
	require.Greater(t, newer.RunID, run.ID)
	unittest.AssertExistsAndLoadBean(t, &backup_model.Object{ID: newer.ID})
	assert.NotNil(t, srv.Object("backups", key(p, newer.ObjectKey)))
}

// A run that lost its lock deletes nothing: another instance may be running the policy.
func TestRetentionSkippedAfterLostLock(t *testing.T) {
	ctx, srv := setup(t)
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "lost", Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "s3", KeepRuns: 5, Enabled: true})
	require.NoError(t, err)
	run1 := runAt(ctx, t, p, 0)
	commit(t, repo, "a")
	run2 := runAt(ctx, t, p, 1)
	store, err := OpenProfile(p.Profile)
	require.NoError(t, err)
	p.KeepRuns = 1
	r := &runner{policy: p, run: run2, store: store}

	globallocktest.LoseLocks(t)
	ok, held, release, err := globallock.TryLock(ctx, lockKey(p.ID))
	require.NoError(t, err)
	require.True(t, ok)
	defer release()
	require.ErrorIs(t, context.Cause(held), globallock.ErrLockLost)
	pruned, err := r.prune(ctx, held)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"runs": 0, "objects": 0}, pruned)
	unittest.AssertExistsAndLoadBean(t, &backup_model.Run{ID: run1.ID})
	assert.NotNil(t, srv.Object("backups", key(p, run1.Catalog)))

	// with the lock, the same retention takes the first run
	pruned, err = r.prune(ctx, ctx)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"runs": 1, "objects": 0}, pruned)
	unittest.AssertNotExistsBean(t, &backup_model.Run{ID: run1.ID})
}

// loseOnDemand is a locker whose lock the test can lose while it is held.
type loseOnDemand struct {
	globallock.Locker
	lose context.CancelCauseFunc
}

func (l *loseOnDemand) TryLock(ctx context.Context, key string) (bool, context.Context, globallock.ReleaseFunc, error) {
	ok, held, release, err := l.Locker.TryLock(ctx, key)
	if ok && err == nil {
		held, l.lose = context.WithCancelCause(held)
	}
	return ok, held, release, err
}

// A lock lost while the retention runs stops it before the next deletion.
func TestRunStopsRetentionWhenLockIsLost(t *testing.T) {
	ctx, srv := setup(t)
	f := flaky(t)
	t.Cleanup(test.MockVariableValue(&setting.Backups.FullInterval, 2*24*time.Hour))
	l := &loseOnDemand{Locker: globallock.NewMemoryLocker()}
	var locker globallock.Locker = l
	globallock.Override.Store(&locker)
	t.Cleanup(func() { globallock.Override.Store(nil) })

	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "midway", Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "s3", KeepRuns: 1, Enabled: true})
	require.NoError(t, err)
	runAt(ctx, t, p, 0)
	chainA := latestBundle(t, 1)
	fullA := key(p, fmt.Sprintf("repos/1/chain-%d/full-%d.bundle", chainA, chainA))
	commit(t, repo, "a")
	run2 := runAt(ctx, t, p, 1)

	// day 2 starts chain B: the retention deletes run 2 and then chain A, but loses the lock on the first deletion
	commit(t, repo, "b")
	f.onDelete = func() { l.lose(globallock.ErrLockLost) }
	run3 := runAt(ctx, t, p, 2)
	require.Equal(t, backup_model.RunSucceeded, run3.Status)
	require.NotEqual(t, chainA, latestBundle(t, 1))
	assert.Nil(t, srv.Object("backups", key(p, run2.Catalog)), "the deletion that was under way")
	assert.NotNil(t, srv.Object("backups", fullA))
	assert.Equal(t, 2, unittest.GetCount(t, &backup_model.Object{PolicyID: p.ID, ChainID: chainA}))

	// the next run prunes
	f.onDelete = nil
	runAt(ctx, t, p, 3)
	assert.Nil(t, srv.Object("backups", fullA))
	unittest.AssertNotExistsBean(t, &backup_model.Object{PolicyID: p.ID, ChainID: chainA})
}

// twoChains gives a policy of repository 1 with three runs, the first two on chain A (a full and an incremental
// bundle) and the third on a new chain, and a runner of the third run whose retention keeps one run: it prunes the
// second run, then the first, then chain A's full bundle and its incremental one.
func twoChains(t *testing.T, name string) (ctx context.Context, srv *storagetest.Server, f *flakyStore, r *runner, runs []*backup_model.Run, chainA []*backup_model.Object) {
	t.Helper()
	ctx, srv = setup(t)
	f = flaky(t)
	t.Cleanup(test.MockVariableValue(&setting.Backups.FullInterval, 2*24*time.Hour))
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	p, err := CreatePolicy(ctx, PolicyOptions{Name: name, Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "s3", KeepRuns: 5, Enabled: true})
	require.NoError(t, err)
	for day := range 3 {
		if day > 0 {
			commit(t, repo, fmt.Sprint(day))
		}
		runs = append(runs, runAt(ctx, t, p, day))
	}
	full := unittest.AssertExistsAndLoadBean(t, &backup_model.Object{PolicyID: p.ID, RunID: runs[0].ID})
	chainA, err = backup_model.FindChainObjects(ctx, p.ID, full.ChainID, 1<<62)
	require.NoError(t, err)
	require.Len(t, chainA, 2)
	require.NotEqual(t, full.ChainID, latestBundle(t, 1))
	p.KeepRuns = 1
	return ctx, srv, f, &runner{policy: p, run: runs[2], store: f, failed: map[int64]bool{}}, runs, chainA
}

// A run that is being stopped (shutdown) no longer renews its lock, so its retention stops like one that lost it,
// whatever ended the lock's context.
func TestRetentionStopsWhenRunIsStopped(t *testing.T) {
	ctx, srv, f, r, runs, chainA := twoChains(t, "stopped")
	held, cancel := context.WithCancel(ctx)
	defer cancel()
	f.onDelete = func() {
		if strings.HasSuffix(f.deletes[len(f.deletes)-1], ".bundle") {
			cancel() // during the first object's deletion
		}
	}
	pruned, err := r.prune(ctx, held)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"runs": 2, "objects": 1}, pruned)
	unittest.AssertNotExistsBean(t, &backup_model.Run{ID: runs[0].ID})
	assert.Nil(t, srv.Object("backups", key(r.policy, chainA[0].ObjectKey)), "the deletion that was under way")
	unittest.AssertExistsAndLoadBean(t, &backup_model.Object{ID: chainA[1].ID})
	assert.NotNil(t, srv.Object("backups", key(r.policy, chainA[1].ObjectKey)))
}

// A lock lost between the deletions of two runs keeps the second one.
func TestRetentionStopsBetweenRuns(t *testing.T) {
	ctx, srv, f, r, runs, chainA := twoChains(t, "between")
	held, lose := context.WithCancelCause(ctx)
	defer lose(nil)
	f.onDelete = func() { lose(globallock.ErrLockLost) } // during the deletion of the second run's catalog
	pruned, err := r.prune(ctx, held)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"runs": 1, "objects": 0}, pruned)
	unittest.AssertNotExistsBean(t, &backup_model.Run{ID: runs[1].ID})
	unittest.AssertExistsAndLoadBean(t, &backup_model.Run{ID: runs[0].ID})
	unittest.AssertExistsAndLoadBean(t, &backup_model.RunRepo{RunID: runs[0].ID})
	assert.NotNil(t, srv.Object("backups", key(r.policy, runs[0].Catalog)))
	assert.Len(t, f.deletes, 1)
	for _, o := range chainA {
		assert.NotNil(t, srv.Object("backups", key(r.policy, o.ObjectKey)))
	}
}

// A newer run that finds a chain's objects in the target and uploads only what is new needs them from the moment
// it looks: the retention of an older run, for which the chain is no longer needed, must leave them alone, also when
// it runs before the newer run has finished the repository.
func TestRetentionKeepsChainReusedByNewerRun(t *testing.T) {
	ctx, srv := setup(t)
	f := flaky(t)
	t.Cleanup(test.MockVariableValue(&setting.Backups.FullInterval, 30*24*time.Hour))
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "reuse", Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "s3", KeepRuns: 5, Enabled: true})
	require.NoError(t, err)
	runAt(ctx, t, p, 0)
	full := unittest.AssertExistsAndLoadBean(t, &backup_model.Object{PolicyID: p.ID, RepoID: 1})

	// the repository leaves the scope for a run, then comes back with a new commit
	scope := func(repos ...string) {
		opts, err := Options(ctx, p)
		require.NoError(t, err)
		opts.Repos = repos
		p, err = UpdatePolicy(ctx, p.Name, opts)
		require.NoError(t, err)
	}
	scope("org3/repo5")
	old := runAt(ctx, t, p, 1)
	require.Equal(t, backup_model.RunSucceeded, old.Status)
	scope("user2/repo1")
	commit(t, repo, "a")

	// while the newer run uploads the incremental bundle, the older run's retention (which keeps one run) runs
	f.onSave = func() {
		if !strings.HasSuffix(f.saves[len(f.saves)-1], ".bundle") {
			return
		}
		f.onSave = nil
		stale := *p
		stale.KeepRuns = 1
		_, err := (&runner{policy: &stale, run: old, store: f, failed: map[int64]bool{}}).prune(ctx, ctx)
		require.NoError(t, err)
	}
	newer := runAt(ctx, t, p, 2)
	require.Nil(t, f.onSave, "the retention ran")
	require.Equal(t, backup_model.RunSucceeded, newer.Status)
	assert.Equal(t, 1, newer.ObjectsSent)
	unittest.AssertExistsAndLoadBean(t, &backup_model.Object{ID: full.ID})
	c := readCatalog(t, srv, "backups", key(p, newer.Catalog))
	require.Len(t, c.Repos, 1)
	require.Len(t, c.Repos[0].Objects, 2)
	for _, o := range c.Repos[0].Objects {
		assert.NotNil(t, srv.Object("backups", key(p, o.Key)), o.Key)
	}
}

// An object's row is deleted before the object: a failure leaves at most an object without a row in the target,
// which no run counts on, and never a row without its object, which every later run would take for uploaded.
func TestRetentionDeletesRowBeforeObject(t *testing.T) {
	ctx, srv, f, r, _, chainA := twoChains(t, "order")
	stored := func(o *backup_model.Object) bool { return srv.Object("backups", key(r.policy, o.ObjectKey)) != nil }
	has := func(o *backup_model.Object) bool {
		ok, err := backup_model.HasObject(ctx, r.policy.ID, o.BundleID)
		require.NoError(t, err)
		return ok
	}

	// the row can't be deleted: the object stays
	restore := test.MockVariableValue(&deleteObjectRow, func(context.Context, int64) (bool, error) { return false, errors.New("database is gone") })
	_, err := r.prune(ctx, ctx)
	require.ErrorContains(t, err, "database is gone")
	restore()
	for _, o := range chainA {
		assert.True(t, has(o))
		assert.True(t, stored(o))
	}

	// the object can't be deleted: its row is gone, so the next run of its repository would upload it again
	f.delErr = func(path string) error {
		if strings.HasSuffix(path, ".bundle") {
			return errors.New("refused")
		}
		return nil
	}
	_, err = r.prune(ctx, ctx)
	require.ErrorContains(t, err, "refused")
	assert.False(t, has(chainA[0]))
	assert.True(t, stored(chainA[0]))
	assert.True(t, has(chainA[1]))

	// a run claims the chain: the rest of it stays
	claim := &backup_model.RunRepo{RunID: r.run.ID, PolicyID: r.policy.ID, RepoID: 1, ChainID: chainA[1].ChainID}
	require.NoError(t, backup_model.InsertRunRepo(ctx, claim))
	f.delErr = nil
	pruned, err := r.prune(ctx, ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, pruned["objects"])
	assert.True(t, has(chainA[1]))
	assert.True(t, stored(chainA[1]))

	require.NoError(t, backup_model.DeleteRunRepo(ctx, claim.ID))
	pruned, err = r.prune(ctx, ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, pruned["objects"])
	assert.False(t, has(chainA[1]))
	assert.False(t, stored(chainA[1]))
}
