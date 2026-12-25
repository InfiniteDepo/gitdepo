// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package projectsnapshot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSnapshotter takes snapshots in memory; onCreate runs inside the snapshot call.
type fakeSnapshotter struct {
	mu       sync.Mutex
	created  int
	onCreate func(ctx context.Context) error
}

func (f *fakeSnapshotter) CreateSnapshot(ctx context.Context, share string) (repostorage.Snapshot, error) {
	if f.onCreate != nil {
		if err := f.onCreate(ctx); err != nil {
			return repostorage.Snapshot{}, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created++
	return repostorage.Snapshot{ID: fmt.Sprintf("snap-%d", f.created), Created: time.Now()}, nil
}

func (f *fakeSnapshotter) ListSnapshots(context.Context, string) ([]repostorage.Snapshot, error) {
	return nil, nil
}

func (f *fakeSnapshotter) DeleteSnapshot(context.Context, string, string) error { return nil }

func (f *fakeSnapshotter) SnapshotPath(share, id string) string { return share + "/" + id }

// pauseEnv is a project with two repositories on its share and a fake snapshotter. Writers wait up to 10s for a
// write lock; a pause waits at most 500ms and holds at most 5s.
func pauseEnv(t *testing.T) (context.Context, *fakeSnapshotter, *repo_model.RepoGroup, []*repo_model.Repository) {
	t.Helper()
	require.NoError(t, unittest.PrepareTestDatabase())
	f := &fakeSnapshotter{}
	t.Cleanup(test.MockVariableValue(&repostorage.GetSnapshotter, func() repostorage.Snapshotter { return f }))
	t.Cleanup(test.MockVariableValue(&setting.RepoStorage.MoveLockTimeout, 10*time.Second))
	t.Cleanup(test.MockVariableValue(&setting.Backups.ProjectSnapshotWritePauseMaxHold, 5*time.Second))
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	group, err := repo_model.CreateRepoGroup(db.DefaultContext, org, strings.ToLower(t.Name()), "")
	require.NoError(t, err)
	repos := []*repo_model.Repository{addRepo(t, group, "one"), addRepo(t, group, "two")}
	return audit_model.WithSystem(t.Context(), "test"), f, group, repos
}

// addRepo puts a repository row on the project's share.
func addRepo(t *testing.T, group *repo_model.RepoGroup, name string) *repo_model.Repository {
	t.Helper()
	r := &repo_model.Repository{
		OwnerID: group.OwnerID, OwnerName: "org3", Name: name, LowerName: name, GroupID: group.ID, GroupName: group.Name,
		StorageShare: group.StorageShare(), StorageFolder: name + ".git",
	}
	require.NoError(t, db.Insert(db.DefaultContext, r))
	return r
}

const pauseWait = 500 * time.Millisecond

// writable reports whether a change of repo gets its write lock now: it waits at most 100ms.
func writable(repo *repo_model.Repository) error {
	old := setting.RepoStorage.MoveLockTimeout
	setting.RepoStorage.MoveLockTimeout = 100 * time.Millisecond
	defer func() { setting.RepoStorage.MoveLockTimeout = old }()
	_, release, err := repo_module.LockWrite(context.Background(), repo)
	if err == nil {
		release()
	}
	return err
}

// auditData is the data of the snapshot's audit entry.
func auditData(t *testing.T, s *repo_model.ProjectSnapshot) map[string]any {
	t.Helper()
	var entries []*audit_model.Entry
	require.NoError(t, db.GetEngine(db.DefaultContext).Where("action = ?", "org.project.snapshot_created").Desc("id").Find(&entries))
	for _, e := range entries {
		var data map[string]any
		require.NoError(t, json.Unmarshal([]byte(e.Data), &data))
		if data["snapshot_id"] == float64(s.ID) {
			return data
		}
	}
	t.Fatalf("no audit entry for snapshot %d", s.ID)
	return nil
}

func TestTakePausesWrites(t *testing.T) {
	ctx, f, group, repos := pauseEnv(t)
	var callDone atomic.Bool
	waited := make(chan error, 1)
	f.onCreate = func(context.Context) error {
		// a push that waits for the pause gets through once it ends, never during the call
		trying := make(chan struct{})
		go func() {
			close(trying)
			_, release, err := repo_module.LockWriteWait(context.Background(), repos[0])
			if err == nil {
				release()
				if !callDone.Load() {
					err = errors.New("a write went through during the pause")
				}
			}
			waited <- err
		}()
		<-trying
		for _, r := range repos {
			err := writable(r)
			assert.True(t, repo_model.IsErrSwitchingStorage(err), "a push during the pause is refused like during a switch: %v", err)
		}
		callDone.Store(true)
		return nil
	}
	s, err := TakeWith(ctx, group, TakeOptions{Reason: "manual", PauseWrites: pauseWait})
	require.NoError(t, err)
	assert.True(t, s.WritesPaused)
	assert.True(t, unittest.AssertExistsAndLoadBean(t, &repo_model.ProjectSnapshot{ID: s.ID}).WritesPaused)
	data := auditData(t, s)
	assert.Equal(t, true, data["writes_paused"])
	assert.Equal(t, "paused", data["pause"])
	select {
	case err := <-waited:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting write never went through")
	}
	for _, r := range repos {
		require.NoError(t, writable(r))
	}

	// without the pause, writes go on
	f.onCreate = func(context.Context) error { return writable(repos[0]) }
	s, err = Take(ctx, group, "manual")
	require.NoError(t, err)
	assert.False(t, s.WritesPaused)
	data = auditData(t, s)
	assert.Equal(t, false, data["writes_paused"])
	assert.Equal(t, "off", data["pause"])
}

func TestTakePauseBusy(t *testing.T) {
	ctx, f, group, repos := pauseEnv(t)
	// a long change of the second repository
	_, releaseOther, err := repo_module.LockWrite(context.Background(), repos[1])
	require.NoError(t, err)
	defer releaseOther()

	var calls int
	f.onCreate = func(context.Context) error {
		calls++
		// the first repository's lock was given back before the crash-consistent snapshot
		return writable(repos[0])
	}
	_, err = TakeWith(ctx, group, TakeOptions{Reason: "manual", PauseWrites: pauseWait, RequirePause: true})
	require.ErrorIs(t, err, ErrWritesBusy)
	assert.Zero(t, calls, "a refused pause takes no snapshot")
	require.NoError(t, writable(repos[0]))

	s, err := TakeWith(ctx, group, TakeOptions{Reason: "schedule", PauseWrites: pauseWait})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.False(t, s.WritesPaused, "the fallback is recorded as crash-consistent")
	assert.Equal(t, "busy", auditData(t, s)["pause"])
	require.NoError(t, writable(repos[0]))

	releaseOther()
	f.onCreate = nil
	s, err = TakeWith(ctx, group, TakeOptions{Reason: "schedule", PauseWrites: pauseWait})
	require.NoError(t, err)
	assert.True(t, s.WritesPaused)
}

func TestTakePauseTooLong(t *testing.T) {
	ctx, f, group, _ := pauseEnv(t)
	// a pause and hold as long as a writer's wait would refuse pushes instead of pausing them
	_, err := TakeWith(ctx, group, TakeOptions{Reason: "manual", PauseWrites: 5 * time.Second, RequirePause: true})
	require.ErrorContains(t, err, "STORAGE_MOVE_LOCK_TIMEOUT")
	assert.Zero(t, f.created)
	s, err := TakeWith(ctx, group, TakeOptions{Reason: "schedule", PauseWrites: 5 * time.Second})
	require.NoError(t, err)
	assert.False(t, s.WritesPaused)
}

func TestTakePauseReposChanged(t *testing.T) {
	ctx, f, group, repos := pauseEnv(t)
	// the pause waits for a change of the second repository; a third one comes onto the share meanwhile
	_, releaseOther, err := repo_module.LockWrite(context.Background(), repos[1])
	require.NoError(t, err)
	third := &repo_model.Repository{
		OwnerID: group.OwnerID, OwnerName: "org3", Name: "three", LowerName: "three", GroupID: group.ID, GroupName: group.Name,
		StorageShare: group.StorageShare(), StorageFolder: "three.git",
	}
	inserted := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		inserted <- db.Insert(db.DefaultContext, third)
		releaseOther()
	}()
	f.onCreate = func(context.Context) error {
		err := writable(third)
		assert.True(t, repo_model.IsErrSwitchingStorage(err), "the repository that came meanwhile is paused too: %v", err)
		return nil
	}
	s, err := TakeWith(ctx, group, TakeOptions{Reason: "manual", PauseWrites: 2 * time.Second, RequirePause: true})
	require.NoError(t, err)
	require.NoError(t, <-inserted)
	assert.True(t, s.WritesPaused)
	require.Len(t, s.Repos, 3)
	assert.Equal(t, "three", s.Repos[2].Name)
}

func TestTakePauseReleasedOnError(t *testing.T) {
	ctx, f, group, repos := pauseEnv(t)
	f.onCreate = func(context.Context) error { return errors.New("azure says no") }
	_, err := TakeWith(ctx, group, TakeOptions{Reason: "manual", PauseWrites: pauseWait})
	require.ErrorContains(t, err, "azure says no")
	for _, r := range repos {
		require.NoError(t, writable(r))
	}
	unittest.AssertNotExistsBean(t, &repo_model.ProjectSnapshot{GroupID: group.ID})
}

func TestTakePauseMaxHold(t *testing.T) {
	ctx, f, group, repos := pauseEnv(t)
	t.Cleanup(test.MockVariableValue(&setting.Backups.ProjectSnapshotWritePauseMaxHold, 100*time.Millisecond))
	f.onCreate = func(ctx context.Context) error {
		// a slow snapshot call: the writes go on once the maximum hold ended, and the call isn't cancelled
		deadline := time.Now().Add(5 * time.Second)
		for writable(repos[0]) != nil {
			if time.Now().After(deadline) {
				return errors.New("the pause outlasted its maximum hold")
			}
		}
		return ctx.Err()
	}
	s, err := TakeWith(ctx, group, TakeOptions{Reason: "manual", PauseWrites: pauseWait})
	require.NoError(t, err)
	assert.False(t, s.WritesPaused, "a pause that ended before the snapshot is recorded as crash-consistent")
	assert.Equal(t, "expired", auditData(t, s)["pause"])
	for _, r := range repos {
		require.NoError(t, writable(r))
	}
}

func TestRunPausesWrites(t *testing.T) {
	_, f, group, repos := pauseEnv(t)
	t.Cleanup(test.MockVariableValue(&setting.Backups.ProjectSnapshots, true))
	t.Cleanup(test.MockVariableValue(&setting.Backups.ProjectSnapshotWritePause, pauseWait))
	f.onCreate = func(context.Context) error {
		if err := writable(repos[0]); !repo_model.IsErrSwitchingStorage(err) {
			return fmt.Errorf("the schedule didn't pause the writes: %v", err)
		}
		return nil
	}
	require.NoError(t, Run(t.Context()))
	s, err := repo_model.LatestProjectSnapshot(db.DefaultContext, group.ID)
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.True(t, s.WritesPaused)
	assert.Equal(t, "schedule", auditData(t, s)["reason"])
}
