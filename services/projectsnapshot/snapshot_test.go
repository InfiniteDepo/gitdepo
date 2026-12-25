// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package projectsnapshot

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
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

// pauseEnv is a project with two repositories on its share and a fake snapshotter. Writers waiting for a write lock
// are refused after 200ms.
func pauseEnv(t *testing.T) (context.Context, *fakeSnapshotter, *repo_model.RepoGroup, []*repo_model.Repository) {
	t.Helper()
	require.NoError(t, unittest.PrepareTestDatabase())
	f := &fakeSnapshotter{}
	t.Cleanup(test.MockVariableValue(&repostorage.GetSnapshotter, func() repostorage.Snapshotter { return f }))
	t.Cleanup(test.MockVariableValue(&setting.RepoStorage.MoveLockTimeout, 200*time.Millisecond))
	t.Cleanup(test.MockVariableValue(&setting.Backups.ProjectSnapshotWritePauseMaxHold, 10*time.Second))
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	group, err := repo_model.CreateRepoGroup(db.DefaultContext, org, strings.ToLower(t.Name()), "")
	require.NoError(t, err)
	var repos []*repo_model.Repository
	for _, name := range []string{"one", "two"} {
		r := &repo_model.Repository{
			OwnerID: org.ID, OwnerName: org.Name, Name: name, LowerName: name, GroupID: group.ID, GroupName: group.Name,
			StorageShare: group.StorageShare(), StorageFolder: name + ".git",
		}
		require.NoError(t, db.Insert(db.DefaultContext, r))
		repos = append(repos, r)
	}
	return audit_model.WithSystem(t.Context(), "test"), f, group, repos
}

// writable reports whether a change of repo gets its write lock now.
func writable(repo *repo_model.Repository) error {
	_, release, err := repo_module.LockWrite(context.Background(), repo)
	if err == nil {
		release()
	}
	return err
}

func TestTakePausesWrites(t *testing.T) {
	ctx, f, group, repos := pauseEnv(t)
	waited := make(chan error, 1)
	f.onCreate = func(context.Context) error {
		for _, r := range repos {
			err := writable(r)
			assert.True(t, repo_model.IsErrSwitchingStorage(err), "a push during the pause is refused like during a switch: %v", err)
		}
		// a push that waits longer than the pause gets through once it ends
		go func() {
			_, release, err := repo_module.LockWriteWait(context.Background(), repos[0])
			if err == nil {
				release()
			}
			waited <- err
		}()
		time.Sleep(50 * time.Millisecond)
		select {
		case err := <-waited:
			t.Errorf("a write went through during the pause: %v", err)
		default:
		}
		return nil
	}
	s, err := TakeWith(ctx, group, TakeOptions{Reason: "manual", PauseWrites: time.Second})
	require.NoError(t, err)
	assert.True(t, s.WritesPaused)
	assert.True(t, unittest.AssertExistsAndLoadBean(t, &repo_model.ProjectSnapshot{ID: s.ID}).WritesPaused)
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
	_, err = TakeWith(ctx, group, TakeOptions{Reason: "manual", PauseWrites: 100 * time.Millisecond, RequirePause: true})
	require.ErrorIs(t, err, ErrWritesBusy)
	assert.Zero(t, calls, "a refused pause takes no snapshot")
	require.NoError(t, writable(repos[0]))

	s, err := TakeWith(ctx, group, TakeOptions{Reason: "schedule", PauseWrites: 100 * time.Millisecond})
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.False(t, s.WritesPaused, "the fallback is recorded as crash-consistent")
	require.NoError(t, writable(repos[0]))

	releaseOther()
	f.onCreate = nil
	s, err = TakeWith(ctx, group, TakeOptions{Reason: "schedule", PauseWrites: 100 * time.Millisecond})
	require.NoError(t, err)
	assert.True(t, s.WritesPaused)
}

func TestTakePauseReleasedOnError(t *testing.T) {
	ctx, f, group, repos := pauseEnv(t)
	f.onCreate = func(context.Context) error { return errors.New("azure says no") }
	_, err := TakeWith(ctx, group, TakeOptions{Reason: "manual", PauseWrites: time.Second})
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
	s, err := TakeWith(ctx, group, TakeOptions{Reason: "manual", PauseWrites: time.Second})
	require.NoError(t, err)
	assert.False(t, s.WritesPaused, "a pause that ended before the snapshot is recorded as crash-consistent")
	for _, r := range repos {
		require.NoError(t, writable(r))
	}
}
