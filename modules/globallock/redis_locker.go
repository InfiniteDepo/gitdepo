// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package globallock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"forgejo.org/modules/log"

	"github.com/redis/go-redis/v9"
)

const redisKeyPrefix = "gitdepo:globallock:"

var (
	// redisLease is how long a lock lives in Redis without renewal, so the lock of a process that died is free
	// again after it. The holder renews it every third of it.
	redisLease = 30 * time.Second
	// redisRetry is how often Lock asks again for a key another process holds.
	redisRetry = 100 * time.Millisecond
	// redisCallTimeout bounds a renewal or release call, which runs even when the caller's context is done.
	redisCallTimeout = 5 * time.Second
)

// Both scripts act only while the key still holds our token, so they never touch another holder's lock.
const (
	redisRenewScript   = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("PEXPIRE", KEYS[1], ARGV[2]) else return 0 end`
	redisReleaseScript = `if redis.call("GET", KEYS[1]) == ARGV[1] then return redis.call("DEL", KEYS[1]) else return 0 end`
)

type redisClient interface {
	SetNX(ctx context.Context, key string, value any, expiration time.Duration) *redis.BoolCmd
	Eval(ctx context.Context, script string, keys []string, args ...any) *redis.Cmd
}

type redisLocker struct {
	client redisClient
}

// NewRedisLocker returns a Locker whose locks hold across every process using the same Redis: SET NX PX with a
// random token, renewed while held, released only by the holder of the token.
func NewRedisLocker(client redisClient) Locker {
	return &redisLocker{client: client}
}

func (l *redisLocker) Lock(ctx context.Context, key string) (context.Context, ReleaseFunc, error) {
	for {
		ok, held, release, err := l.TryLock(ctx, key)
		if ok || err != nil {
			return held, release, err
		}
		select {
		case <-ctx.Done():
			return ctx, noRelease, ctx.Err()
		case <-time.After(redisRetry):
		}
	}
}

func (l *redisLocker) TryLock(ctx context.Context, key string) (bool, context.Context, ReleaseFunc, error) {
	if err := ctx.Err(); err != nil {
		return false, ctx, noRelease, err
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return false, ctx, noRelease, err
	}
	token, rkey := hex.EncodeToString(b[:]), redisKeyPrefix+key
	acquired := time.Now()
	ok, err := l.client.SetNX(ctx, rkey, token, redisLease).Result()
	if err != nil {
		// Redis may have applied the SET before the error (a cancelled context, a lost reply): remove the key if it
		// holds our token, so it doesn't block everyone for a lease.
		l.release(ctx, key, rkey, token)
		return false, ctx, noRelease, fmt.Errorf("global lock %q: %w", key, err)
	}
	if !ok {
		return false, ctx, noRelease, nil
	}

	held, cancel := context.WithCancelCause(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		l.renew(held, cancel, key, rkey, token, acquired)
	}()
	var once sync.Once
	return true, held, func() {
		once.Do(func() {
			cancel(context.Canceled)
			<-stopped
			l.release(ctx, key, rkey, token)
		})
	}, nil
}

// release deletes rkey if it still holds token, also when ctx is done.
func (l *redisLocker) release(ctx context.Context, key, rkey, token string) {
	callCtx, done := context.WithTimeout(context.WithoutCancel(ctx), redisCallTimeout)
	defer done()
	if err := l.client.Eval(callCtx, redisReleaseScript, []string{rkey}, token).Err(); err != nil {
		log.Warn("global lock %q: release failed, it expires within %v: %v", key, redisLease, err)
	}
}

// renew extends the lease every third of it until held is done. It cancels held with ErrLockLost when the key no
// longer holds our token, or when renewals failed for so long that the lease may run out before the next one.
func (l *redisLocker) renew(held context.Context, cancel context.CancelCauseFunc, key, rkey, token string, lastOK time.Time) {
	interval := redisLease / 3
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-held.Done():
			return
		case <-ticker.C:
		}
		sent := time.Now()
		callCtx, done := context.WithTimeout(context.WithoutCancel(held), redisCallTimeout)
		n, err := l.client.Eval(callCtx, redisRenewScript, []string{rkey}, token, redisLease.Milliseconds()).Int()
		done()
		switch {
		case err == nil && n == 1:
			lastOK = sent
		case err == nil:
			log.Error("global lock %q: lost, another process may hold it now", key)
			cancel(ErrLockLost)
			return
		case time.Since(lastOK)+interval >= redisLease:
			log.Error("global lock %q: renewal failed, giving it up: %v", key, err)
			cancel(ErrLockLost)
			return
		default:
			log.Warn("global lock %q: renewal failed, retrying: %v", key, err)
		}
	}
}
