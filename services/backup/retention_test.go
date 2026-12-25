// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package backup

import (
	"context"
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
