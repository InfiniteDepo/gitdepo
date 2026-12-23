// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package globallocktest runs code against global locks that another instance holds.
package globallocktest

import (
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

// Instances makes this instance use a locker of the backend until the test ends and returns the locker of another
// instance that shares its locks: a Redis locker with a client of its own, or the same memory locker.
func Instances(t testing.TB, backend string) globallock.Locker {
	this := globallock.NewMemoryLocker()
	other := this
	if backend == "redis" {
		this, other = globallock.NewRedisLocker(client(t)), globallock.NewRedisLocker(client(t))
	}
	globallock.Override.Store(&this)
	t.Cleanup(func() { globallock.Override.Store(nil) })
	return other
}

// Hold takes key with the locker of another instance and returns its release, which the test's end calls too.
func Hold(t testing.TB, other globallock.Locker, key string) globallock.ReleaseFunc {
	ok, _, release, err := other.TryLock(t.Context(), key)
	require.NoError(t, err)
	require.True(t, ok, "%s is free", key)
	t.Cleanup(release)
	return release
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
