// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package globallock gives out locks that hold across every process of an installation: with [global_lock]
// SERVICE_TYPE = redis, two pods never hold the same key at once. The default, memory, holds them within one
// process, which is enough for a single instance.
package globallock

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"forgejo.org/modules/nosql"
	"forgejo.org/modules/setting"
)

// ErrLockLost is the cause of a held context's cancellation when its lock could not be renewed: another
// process may hold the key now, so the work under the lock must stop.
var ErrLockLost = errors.New("global lock lost")

// ReleaseFunc releases a lock. Calling it again does nothing.
type ReleaseFunc func()

// Locker gives out locks by key.
type Locker interface {
	// Lock waits until it holds key or ctx is done. The returned context is a child of ctx that is cancelled
	// when the lock is released or lost (cause ErrLockLost): do the work under the lock with it. On an error,
	// ctx itself and a no-op release are returned.
	Lock(ctx context.Context, key string) (context.Context, ReleaseFunc, error)
	// TryLock is Lock without waiting: ok is false while another holder has key.
	TryLock(ctx context.Context, key string) (ok bool, held context.Context, release ReleaseFunc, err error)
}

var (
	defaultOnce   sync.Once
	defaultLocker atomic.Pointer[Locker]
)

// DefaultLocker is the locker of [global_lock], created on first use.
func DefaultLocker() Locker {
	defaultOnce.Do(func() {
		var l Locker
		if setting.GlobalLock.ServiceType == "redis" {
			l = NewRedisLocker(nosql.GetManager().GetRedisClient(setting.GlobalLock.ServiceConnStr))
		} else {
			l = NewMemoryLocker()
		}
		defaultLocker.Store(&l)
	})
	return *defaultLocker.Load()
}

// SetDefaultLocker makes l the DefaultLocker, for tests that stand in for another backend; it returns a function
// that restores the previous one.
func SetDefaultLocker(l Locker) (restore func()) {
	old := DefaultLocker()
	defaultLocker.Store(&l)
	return func() { defaultLocker.Store(&old) }
}

// Lock locks key with the DefaultLocker.
func Lock(ctx context.Context, key string) (context.Context, ReleaseFunc, error) {
	return DefaultLocker().Lock(ctx, key)
}

// TryLock tries to lock key with the DefaultLocker.
func TryLock(ctx context.Context, key string) (bool, context.Context, ReleaseFunc, error) {
	return DefaultLocker().TryLock(ctx, key)
}

func noRelease() {}
