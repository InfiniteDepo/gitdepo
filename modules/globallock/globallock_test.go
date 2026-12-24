// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package globallock

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forgejo.org/modules/nosql"
	"forgejo.org/modules/test"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// newRedisClient connects to TEST_REDIS_SERVER (host:port) with a client of its own, as another process would.
func newRedisClient(t *testing.T) *redis.Client {
	host := os.Getenv("TEST_REDIS_SERVER")
	if host == "" {
		t.Skip("TEST_REDIS_SERVER is not set")
	}
	c := redis.NewClient(&redis.Options{Addr: host})
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Ping(t.Context()).Err())
	return c
}

// lockers returns two lockers that share their locks: two processes on one Redis, or one memory locker twice.
func lockers(t *testing.T, backend string) (Locker, Locker) {
	if backend == "memory" {
		l := NewMemoryLocker()
		return l, l
	}
	return NewRedisLocker(newRedisClient(t)), NewRedisLocker(newRedisClient(t))
}

func testKey(t *testing.T) string {
	return t.Name() + "-" + time.Now().Format(time.RFC3339Nano)
}

func TestLocker(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			t.Run("MutualExclusion", func(t *testing.T) {
				a, b := lockers(t, backend)
				key := testKey(t)
				var holders, maxHolders, done atomic.Int32
				var wg sync.WaitGroup
				for i := range 20 {
					wg.Go(func() {
						l := a
						if i%2 == 1 {
							l = b
						}
						_, release, err := l.Lock(t.Context(), key)
						if err != nil {
							t.Error(err)
							return
						}
						n := holders.Add(1)
						for m := maxHolders.Load(); n > m && !maxHolders.CompareAndSwap(m, n); m = maxHolders.Load() {
						}
						time.Sleep(5 * time.Millisecond)
						holders.Add(-1)
						done.Add(1)
						release()
					})
				}
				wg.Wait()
				assert.EqualValues(t, 1, maxHolders.Load())
				assert.EqualValues(t, 20, done.Load())
			})

			t.Run("TryLock", func(t *testing.T) {
				a, b := lockers(t, backend)
				key := testKey(t)
				ok, held, release, err := a.TryLock(t.Context(), key)
				require.NoError(t, err)
				require.True(t, ok)

				ok, _, release2, err := b.TryLock(t.Context(), key)
				require.NoError(t, err)
				assert.False(t, ok)
				release2() // a no-op

				ok, _, _, err = b.TryLock(t.Context(), key+"-other")
				require.NoError(t, err)
				assert.True(t, ok, "another key is free")

				require.NoError(t, held.Err())
				release()
				require.ErrorIs(t, held.Err(), context.Canceled, "release cancels the held context")
				release() // twice is harmless

				ok, _, release, err = b.TryLock(t.Context(), key)
				require.NoError(t, err)
				assert.True(t, ok)
				release()
			})

			t.Run("ContextCancelled", func(t *testing.T) {
				a, b := lockers(t, backend)
				key := testKey(t)
				_, release, err := a.Lock(t.Context(), key)
				require.NoError(t, err)
				defer release()

				ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
				defer cancel()
				start := time.Now()
				got, release2, err := b.Lock(ctx, key)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.Less(t, time.Since(start), 5*time.Second)
				assert.Equal(t, ctx, got)
				release2()

				cancelled, cancel := context.WithCancel(t.Context())
				cancel()
				_, _, err = b.Lock(cancelled, key+"-free")
				require.ErrorIs(t, err, context.Canceled, "a done context gets no lock, even a free one")
				_, _, _, err = b.TryLock(cancelled, key+"-free")
				require.ErrorIs(t, err, context.Canceled)

				parent, cancelParent := context.WithCancel(t.Context())
				held, release3, err := b.Lock(parent, key+"-parent")
				require.NoError(t, err)
				defer release3()
				cancelParent()
				require.ErrorIs(t, held.Err(), context.Canceled, "the held context is a child of the caller's")
			})

			t.Run("WaitsForRelease", func(t *testing.T) {
				a, b := lockers(t, backend)
				key := testKey(t)
				_, release, err := a.Lock(t.Context(), key)
				require.NoError(t, err)
				got := make(chan struct{})
				go func() {
					_, release, err := b.Lock(t.Context(), key)
					assert.NoError(t, err)
					close(got)
					release()
				}()
				select {
				case <-got:
					t.Fatal("got a held lock")
				case <-time.After(300 * time.Millisecond):
				}
				release()
				select {
				case <-got:
				case <-time.After(5 * time.Second):
					t.Fatal("never got the released lock")
				}
			})
		})
	}
}

func TestRedisLeaseExpiry(t *testing.T) {
	client := newRedisClient(t)
	defer test.MockVariableValue(&redisRetry, 20*time.Millisecond)()
	key := testKey(t)

	// a process that died while holding key: its lock is in Redis and nobody renews it
	require.NoError(t, client.Set(t.Context(), redisKeyPrefix+key, "dead-holder", 500*time.Millisecond).Err())

	l := NewRedisLocker(newRedisClient(t))
	ok, _, _, err := l.TryLock(t.Context(), key)
	require.NoError(t, err)
	require.False(t, ok)

	start := time.Now()
	_, release, err := l.Lock(t.Context(), key)
	require.NoError(t, err)
	defer release()
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestRedisRenewal(t *testing.T) {
	client := newRedisClient(t)
	defer test.MockVariableValue(&redisLease, 600*time.Millisecond)()
	key := testKey(t)

	a, b := NewRedisLocker(newRedisClient(t)), NewRedisLocker(newRedisClient(t))
	held, release, err := a.Lock(t.Context(), key)
	require.NoError(t, err)
	time.Sleep(4 * redisLease) // without renewal it would have expired long ago

	require.NoError(t, held.Err())
	ok, _, _, err := b.TryLock(t.Context(), key)
	require.NoError(t, err)
	assert.False(t, ok, "the holder renews its lease")
	ttl, err := client.PTTL(t.Context(), redisKeyPrefix+key).Result()
	require.NoError(t, err)
	assert.Positive(t, ttl)

	release()
	exists, err := client.Exists(t.Context(), redisKeyPrefix+key).Result()
	require.NoError(t, err)
	assert.Zero(t, exists, "release deletes the key")
}

func TestRedisReleaseKeepsOtherHolder(t *testing.T) {
	client := newRedisClient(t)
	defer test.MockVariableValue(&redisLease, 600*time.Millisecond)()
	key := testKey(t)

	held, release, err := NewRedisLocker(newRedisClient(t)).Lock(t.Context(), key)
	require.NoError(t, err)

	// our lease ran out (a long pause, say) and another process took the key
	require.NoError(t, client.Set(t.Context(), redisKeyPrefix+key, "other-holder", time.Minute).Err())

	select {
	case <-held.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the next renewal did not notice the lost lock")
	}
	require.ErrorIs(t, context.Cause(held), ErrLockLost)

	release()
	val, err := client.Get(t.Context(), redisKeyPrefix+key).Result()
	require.NoError(t, err)
	assert.Equal(t, "other-holder", val, "release never removes another holder's lock")
	ttl, err := client.PTTL(t.Context(), redisKeyPrefix+key).Result()
	require.NoError(t, err)
	assert.Greater(t, ttl, 30*time.Second, "nor renews it")
}

// The renewal cases need no Redis server: a mock client answers.
func TestRedisRenewalFailures(t *testing.T) {
	defer test.MockVariableValue(&redisLease, 300*time.Millisecond)()

	newLocker := func(t *testing.T, renew *redis.Cmd) Locker {
		c := nosql.NewMockRedisClient(t)
		c.EXPECT().SetNX(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(redis.NewBoolResult(true, nil))
		c.EXPECT().Eval(mock.Anything, redisRenewScript, mock.Anything, mock.Anything, mock.Anything).Return(renew).Maybe()
		c.EXPECT().Eval(mock.Anything, redisReleaseScript, mock.Anything, mock.Anything).Return(redis.NewCmdResult(int64(0), nil))
		return NewRedisLocker(c)
	}

	for name, renew := range map[string]*redis.Cmd{
		"Lost":  redis.NewCmdResult(int64(0), nil),
		"Error": redis.NewCmdResult(nil, errors.New("connection refused")),
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			held, release, err := newLocker(t, renew).Lock(t.Context(), "key")
			require.NoError(t, err)
			defer release()
			select {
			case <-held.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the holder's context was not cancelled")
			}
			require.ErrorIs(t, context.Cause(held), ErrLockLost)
			assert.Less(t, time.Since(start), redisLease+100*time.Millisecond, "cancelled before the lease ran out")
		})
	}

	t.Run("TransientError", func(t *testing.T) {
		c := nosql.NewMockRedisClient(t)
		c.EXPECT().SetNX(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(redis.NewBoolResult(true, nil))
		var calls atomic.Int32
		c.EXPECT().Eval(mock.Anything, redisRenewScript, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, string, []string, ...any) *redis.Cmd {
				if calls.Add(1)%2 == 1 {
					return redis.NewCmdResult(nil, errors.New("timeout"))
				}
				return redis.NewCmdResult(int64(1), nil)
			},
		)
		c.EXPECT().Eval(mock.Anything, redisReleaseScript, mock.Anything, mock.Anything).Return(redis.NewCmdResult(int64(1), nil))
		held, release, err := NewRedisLocker(c).Lock(t.Context(), "key")
		require.NoError(t, err)
		time.Sleep(4 * redisLease)
		require.NoError(t, held.Err(), "one failed renewal between good ones keeps the lock")
		assert.GreaterOrEqual(t, calls.Load(), int32(6))
		release()
	})
}

// A SET that failed on our side may have been applied: TryLock removes the key if it holds the token it sent.
func TestRedisSetErrorReleases(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := nosql.NewMockRedisClient(t)
	var sent any
	c.EXPECT().SetNX(mock.Anything, "gitdepo:globallock:key", mock.Anything, redisLease).RunAndReturn(
		func(_ context.Context, _ string, value any, _ time.Duration) *redis.BoolCmd {
			sent = value
			cancel() // the caller gives up while the SET is on its way
			return redis.NewBoolResult(false, context.Canceled)
		},
	)
	var released []any
	c.EXPECT().Eval(mock.Anything, redisReleaseScript, []string{"gitdepo:globallock:key"}, mock.Anything).RunAndReturn(
		func(ctx context.Context, _ string, _ []string, args ...any) *redis.Cmd {
			require.NoError(t, ctx.Err(), "the release runs even when the caller's context is done")
			released = args
			return redis.NewCmdResult(int64(1), nil)
		},
	)

	ok, _, _, err := NewRedisLocker(c).TryLock(ctx, "key")
	require.ErrorIs(t, err, context.Canceled)
	assert.False(t, ok)
	require.NotNil(t, sent)
	assert.Equal(t, []any{sent}, released)
}

func TestRWLocker(t *testing.T) {
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			if backend == "redis" {
				defer test.MockVariableValue(&redisRetry, 10*time.Millisecond)()
			}
			waitCtx := func(d time.Duration) context.Context {
				ctx, cancel := context.WithTimeout(t.Context(), d)
				t.Cleanup(cancel)
				return ctx
			}

			t.Run("SharedHolders", func(t *testing.T) {
				a, b := lockers(t, backend)
				key := testKey(t)
				_, r1, err := a.RLock(t.Context(), key)
				require.NoError(t, err)
				_, r2, err := b.RLock(waitCtx(5*time.Second), key)
				require.NoError(t, err, "shared holders don't wait for each other")
				_, _, err = b.WLock(waitCtx(200*time.Millisecond), key)
				require.ErrorIs(t, err, context.DeadlineExceeded, "an exclusive holder waits for every shared one")
				r1()
				_, _, err = b.WLock(waitCtx(200*time.Millisecond), key)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				r2()
				_, w, err := b.WLock(waitCtx(5*time.Second), key)
				require.NoError(t, err)
				w()
			})

			t.Run("ExclusiveStopsNewShared", func(t *testing.T) {
				a, b := lockers(t, backend)
				key := testKey(t)
				_, r1, err := a.RLock(t.Context(), key)
				require.NoError(t, err)

				got := make(chan ReleaseFunc, 1)
				go func() {
					_, w, err := b.WLock(waitCtx(10*time.Second), key)
					assert.NoError(t, err)
					got <- w
				}()
				// once the exclusive holder waits, a new shared holder waits too
				require.Eventually(t, func() bool {
					ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
					defer cancel()
					_, r, err := a.RLock(ctx, key)
					if err == nil {
						r()
						return false
					}
					return true
				}, 5*time.Second, 20*time.Millisecond)

				r1()
				w := <-got
				_, _, err = a.RLock(waitCtx(200*time.Millisecond), key)
				require.ErrorIs(t, err, context.DeadlineExceeded, "no shared holder while the exclusive one holds the key")
				_, _, err = a.WLock(waitCtx(200*time.Millisecond), key)
				require.ErrorIs(t, err, context.DeadlineExceeded, "one exclusive holder at a time")
				w()
				_, r, err := a.RLock(waitCtx(5*time.Second), key)
				require.NoError(t, err)
				r()
			})

			t.Run("ExclusiveGivesUp", func(t *testing.T) {
				a, b := lockers(t, backend)
				key := testKey(t)
				_, r1, err := a.RLock(t.Context(), key)
				require.NoError(t, err)
				defer r1()
				_, _, err = b.WLock(waitCtx(200*time.Millisecond), key)
				require.ErrorIs(t, err, context.DeadlineExceeded)
				// a waiter that gave up no longer stops shared holders
				_, r2, err := b.RLock(waitCtx(5*time.Second), key)
				require.NoError(t, err)
				r2()
			})

			t.Run("ApartFromLock", func(t *testing.T) {
				a, b := lockers(t, backend)
				key := testKey(t)
				_, release, err := a.Lock(t.Context(), key)
				require.NoError(t, err)
				defer release()
				_, w, err := b.WLock(waitCtx(5*time.Second), key)
				require.NoError(t, err, "RLock and WLock keys are apart from Lock keys")
				w()
			})
		})
	}
}

func TestRedisSharedLeaseExpiry(t *testing.T) {
	client := newRedisClient(t)
	defer test.MockVariableValue(&redisRetry, 20*time.Millisecond)()
	key := testKey(t)
	_, shared := rwKeys(key)

	// a process that died while holding key shared: its lease ends in half a second and nobody renews it
	require.NoError(t, client.Eval(t.Context(), redisNowLua+`redis.call("ZADD", KEYS[1], now + 500, "dead-holder") return 1`, []string{shared}).Err())

	l := NewRedisLocker(newRedisClient(t))
	start := time.Now()
	_, release, err := l.WLock(t.Context(), key)
	require.NoError(t, err)
	defer release()
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestRedisSharedRenewal(t *testing.T) {
	defer test.MockVariableValue(&redisLease, 600*time.Millisecond)()
	defer test.MockVariableValue(&redisRetry, 20*time.Millisecond)()
	key := testKey(t)

	a, b := NewRedisLocker(newRedisClient(t)), NewRedisLocker(newRedisClient(t))
	held, release, err := a.RLock(t.Context(), key)
	require.NoError(t, err)
	time.Sleep(4 * redisLease) // without renewal it would have expired long ago
	require.NoError(t, held.Err())
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_, _, err = b.WLock(ctx, key)
	require.ErrorIs(t, err, context.DeadlineExceeded, "the shared holder renews its lease")
	release()
}
