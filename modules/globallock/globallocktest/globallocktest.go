// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package globallocktest runs code against global locks that another holder takes: another caller of the same memory
// locker, or another instance on the same Redis.
package globallocktest

import (
	"context"
	"errors"
	"os"
	"testing"

	"forgejo.org/modules/globallock"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Backends are the lock backends to test: memory, and redis when TEST_REDIS_SERVER (host:port) is set.
func Backends() []string {
	if os.Getenv("TEST_REDIS_SERVER") == "" {
		return []string{"memory"}
	}
	return []string{"memory", "redis"}
}

// OtherHolder makes the code under test use a locker of the backend until the test ends and returns the locker of
// another holder that shares its locks: the same memory locker, or a Redis locker with a client of its own (another
// instance).
func OtherHolder(t testing.TB, backend string) globallock.Locker {
	this := globallock.NewMemoryLocker()
	other := this
	if backend == "redis" {
		this, other = globallock.NewRedisLocker(client(t)), globallock.NewRedisLocker(client(t))
	}
	globallock.Override.Store(&this)
	t.Cleanup(func() { globallock.Override.Store(nil) })
	return other
}

// Hold takes key with the other holder's locker and returns its release, which the test's end calls too.
func Hold(t testing.TB, other globallock.Locker, key string) globallock.ReleaseFunc {
	ok, _, release, err := other.TryLock(t.Context(), key)
	require.NoError(t, err)
	require.True(t, ok, "%s is free", key)
	t.Cleanup(release)
	return release
}

// LoseLocks makes every lock taken until the test ends lost right away: its held context is cancelled with
// globallock.ErrLockLost, as when a Redis lease can't be renewed.
func LoseLocks(t testing.TB) {
	var l globallock.Locker = losingLocker{globallock.NewMemoryLocker()}
	globallock.Override.Store(&l)
	t.Cleanup(func() { globallock.Override.Store(nil) })
}

type losingLocker struct{ globallock.Locker }

func lose(held context.Context) context.Context {
	held, cancel := context.WithCancelCause(held)
	cancel(globallock.ErrLockLost)
	return held
}

func (l losingLocker) Lock(ctx context.Context, key string) (context.Context, globallock.ReleaseFunc, error) {
	held, release, err := l.Locker.Lock(ctx, key)
	if err != nil {
		return held, release, err
	}
	return lose(held), release, nil
}

func (l losingLocker) RLock(ctx context.Context, key string) (context.Context, globallock.ReleaseFunc, error) {
	held, release, err := l.Locker.RLock(ctx, key)
	if err != nil {
		return held, release, err
	}
	return lose(held), release, nil
}

func (l losingLocker) WLock(ctx context.Context, key string) (context.Context, globallock.ReleaseFunc, error) {
	held, release, err := l.Locker.WLock(ctx, key)
	if err != nil {
		return held, release, err
	}
	return lose(held), release, nil
}

func (l losingLocker) TryLock(ctx context.Context, key string) (bool, context.Context, globallock.ReleaseFunc, error) {
	ok, held, release, err := l.Locker.TryLock(ctx, key)
	if !ok || err != nil {
		return ok, held, release, err
	}
	return true, lose(held), release, nil
}

// ErrUnreachable is the error of every lock taken under FailLocks.
var ErrUnreachable = errors.New("lock service unreachable (test)")

// FailLocks makes every lock taken until the test ends fail with ErrUnreachable, as when Redis can't be reached.
func FailLocks(t testing.TB) {
	var l globallock.Locker = failingLocker{}
	globallock.Override.Store(&l)
	t.Cleanup(func() { globallock.Override.Store(nil) })
}

type failingLocker struct{}

func (failingLocker) Lock(ctx context.Context, _ string) (context.Context, globallock.ReleaseFunc, error) {
	return ctx, func() {}, ErrUnreachable
}

func (failingLocker) TryLock(ctx context.Context, _ string) (bool, context.Context, globallock.ReleaseFunc, error) {
	return false, ctx, func() {}, ErrUnreachable
}

func (failingLocker) RLock(ctx context.Context, _ string) (context.Context, globallock.ReleaseFunc, error) {
	return ctx, func() {}, ErrUnreachable
}

func (failingLocker) WLock(ctx context.Context, _ string) (context.Context, globallock.ReleaseFunc, error) {
	return ctx, func() {}, ErrUnreachable
}

func client(t testing.TB) *redis.Client {
	host := os.Getenv("TEST_REDIS_SERVER")
	if host == "" {
		t.Skip("TEST_REDIS_SERVER is not set")
	}
	c := redis.NewClient(&redis.Options{Addr: host})
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Ping(t.Context()).Err())
	return c
}
