// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repository

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/setting"
)

// WriteLockKey is the per-repository lock every change of git data holds shared, and a storage switch exclusively
// (see docs/storage-layout.md).
func WriteLockKey(repoID int64) string {
	return fmt.Sprintf("repo_write_%d", repoID)
}

type writeHeldKey int64

// WriteHeldKey is the context key that marks the repository's write lock as held by the caller: the hooks of a push
// set it (the push holds the lock), so a change they make never waits for a switch that waits for the push.
func WriteHeldKey(repoID int64) any {
	return writeHeldKey(repoID)
}

// WithWrite runs f under LockWrite, with the context that holds it.
func WithWrite(ctx context.Context, repo *repo_model.Repository, f func(ctx context.Context) error) error {
	held, release, err := LockWrite(ctx, repo)
	if err != nil {
		return err
	}
	defer release()
	return f(held)
}

// WithWriteWait runs f under LockWriteWait, with the context that holds it.
func WithWriteWait(ctx context.Context, repo *repo_model.Repository, f func(ctx context.Context) error) error {
	held, release, err := LockWriteWait(ctx, repo)
	if err != nil {
		return err
	}
	defer release()
	return f(held)
}

// LockWrite holds the repository's write lock shared until release is called: every change of git data takes it, so
// it waits for a storage switch. A change that waits longer than [repository] STORAGE_MOVE_LOCK_TIMEOUT is refused
// with repo_model.ErrSwitchingStorage, and so is every change while a move made the repository read-only
// (repo_model.IsReadOnlyForMove). The work under the lock uses the returned context: a LockWrite of the same
// repository with it (a change that calls another one) holds nothing more and never waits. Once held, repo's storage
// location is read again, so paths taken from repo afterwards are the current ones; a git repository opened before
// must be opened again when repo.RepoPath() changed.
//
// A nested change reached with another context (an HTTP request of the hooks of a push) waits for the switch like any
// other; the switch gives up waiting for the running changes before the change's timeout ends, so it goes on then.
func LockWrite(ctx context.Context, repo *repo_model.Repository) (context.Context, func(), error) {
	if ctx.Value(writeHeldKey(repo.ID)) != nil {
		return ctx, func() {}, refreshLocation(ctx, repo)
	}
	waitCtx, cancel := context.WithTimeout(ctx, setting.RepoStorage.MoveLockTimeout)
	defer cancel()
	held, release, err := lockWrite(ctx, waitCtx, repo)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, nil, repo_model.ErrSwitchingStorage{RepoID: repo.ID}
	}
	if err != nil {
		return nil, nil, err
	}
	// read under the lock: a change that passes holds it, so the move's cutover waits for it
	readOnly, err := repo_model.IsReadOnlyForMove(ctx, repo.ID)
	if err != nil || readOnly {
		release()
		if err == nil {
			err = repo_model.ErrSwitchingStorage{RepoID: repo.ID, ReadOnly: true}
		}
		return nil, nil, err
	}
	return held, release, nil
}

// LockWriteWait is LockWrite without the timeout, for background work that must not be dropped (auto merge, the
// merge queue, mirror syncs): it waits until ctx is done. It doesn't refuse a read-only move: the work finishes changes
// accepted before it (the move's cutover copies them), and auto merge and the merge queue check
// repo_model.IsReadOnlyForMove themselves and wait for the move to end.
func LockWriteWait(ctx context.Context, repo *repo_model.Repository) (context.Context, func(), error) {
	if ctx.Value(writeHeldKey(repo.ID)) != nil {
		return ctx, func() {}, refreshLocation(ctx, repo)
	}
	return lockWrite(ctx, ctx, repo)
}

// ErrWriteBusy is returned by LockWriteExclusive when the running changes didn't end in time.
var ErrWriteBusy = errors.New("the repository is being changed: try again later")

// LockWriteExclusive holds the repository's write lock exclusively: every change of git data, a push included, waits
// (and is refused after [repository] STORAGE_MOVE_LOCK_TIMEOUT), so the repository is read-only until release. It
// waits at most STORAGE_MOVE_LOCK_TIMEOUT for running changes to end, else ErrWriteBusy.
func LockWriteExclusive(ctx context.Context, repoID int64) (context.Context, func(), error) {
	return LockWriteExclusiveWithin(ctx, repoID, setting.RepoStorage.MoveLockTimeout)
}

// LockWriteExclusiveWithin is LockWriteExclusive that waits at most wait for running changes to end.
func LockWriteExclusiveWithin(ctx context.Context, repoID int64, wait time.Duration) (context.Context, func(), error) {
	lockCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(wait, cancel)
	held, release, err := globallock.WLock(lockCtx, WriteLockKey(repoID))
	if !timer.Stop() {
		if err == nil {
			release()
		}
		cancel()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, ErrWriteBusy
	}
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return context.WithValue(held, writeHeldKey(repoID), true), func() {
		release()
		cancel()
	}, nil
}

// lockWrite waits for the shared lock as long as waitCtx allows; the hold lasts as long as ctx.
func lockWrite(ctx, waitCtx context.Context, repo *repo_model.Repository) (context.Context, func(), error) {
	lockCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(waitCtx, cancel)
	held, release, err := globallock.RLock(lockCtx, WriteLockKey(repo.ID))
	if !stop() { // waitCtx ended while waiting
		if err == nil {
			release()
		}
		cancel()
		return nil, nil, waitCtx.Err()
	}
	if err != nil {
		cancel()
		return nil, nil, err
	}
	unlock := func() {
		release()
		cancel()
	}
	if err := refreshLocation(ctx, repo); err != nil {
		unlock()
		return nil, nil, err
	}
	return context.WithValue(held, writeHeldKey(repo.ID), true), unlock, nil
}

// locationMu orders the location updates of refreshLocation: callers share a *Repository across goroutines (the
// parallel lock calls of one request), so the struct is written only when the location really changed, under it.
var locationMu sync.Mutex

// refreshLocation reads the repository's location again: it doesn't change while the write lock is held.
func refreshLocation(ctx context.Context, repo *repo_model.Repository) error {
	share, folder, err := repo_model.GetStorageLocation(ctx, repo.ID)
	if err != nil {
		return err
	}
	locationMu.Lock()
	defer locationMu.Unlock()
	if repo.StorageShare != share || repo.StorageFolder != folder {
		repo.StorageShare, repo.StorageFolder = share, folder
	}
	return nil
}

// LockWriteGitRepo is LockWrite for a change made through gitRepo, a git repository of repo opened before: when the
// repository was switched meanwhile, the returned one is opened at its new location (and closed on release).
func LockWriteGitRepo(ctx context.Context, repo *repo_model.Repository, gitRepo *git.Repository) (context.Context, *git.Repository, func(), error) {
	held, release, err := LockWrite(ctx, repo)
	if err != nil {
		return nil, nil, nil, err
	}
	if gitRepo == nil || gitRepo.Path == repo.RepoPath() {
		return held, gitRepo, release, nil
	}
	opened, err := git.OpenRepository(held, repo.RepoPath())
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	return held, opened, func() {
		opened.Close()
		release()
	}, nil
}
