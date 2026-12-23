// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cron

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// redisClient connects to TEST_REDIS_SERVER with a client of its own, as another instance would.
func redisClient(t *testing.T) *redis.Client {
	host := os.Getenv("TEST_REDIS_SERVER")
	if host == "" {
		t.Skip("TEST_REDIS_SERVER is not set")
	}
	c := redis.NewClient(&redis.Options{Addr: host})
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.Ping(t.Context()).Err())
	return c
}

// instances makes this instance use one locker and returns the locker of "another instance" on the same backend:
// two Redis lockers with clients of their own, or the same memory locker.
func instances(t *testing.T, backend string) globallock.Locker {
	this := globallock.NewMemoryLocker()
	other := this
	if backend == "redis" {
		this, other = globallock.NewRedisLocker(redisClient(t)), globallock.NewRedisLocker(redisClient(t))
	}
	globallock.Override.Store(&this)
	t.Cleanup(func() { globallock.Override.Store(nil) })
	return other
}

func newCountingTask(t *testing.T, schedule string, runs *atomic.Int32) *Task {
	return &Task{Name: t.Name() + time.Now().Format(time.RFC3339Nano), config: &BaseConfig{Schedule: schedule}, fun: func(context.Context, *user_model.User, Config) error {
		runs.Add(1)
		return nil
	}}
}

func TestCronSingleInstance(t *testing.T) {
	defer test.MockVariableValue(&setting.Maintenance.Mode, setting.MaintenanceOff)()
	for _, backend := range []string{"memory", "redis"} {
		t.Run(backend, func(t *testing.T) {
			t.Run("OneRunPerTick", func(t *testing.T) {
				other := instances(t, backend)
				var runs atomic.Int32
				task := newCountingTask(t, "@every 1h", &runs)

				// both instances' schedulers fire the same tick
				start := make(chan struct{})
				var wg sync.WaitGroup
				wg.Go(func() {
					<-start
					task.Run()
				})
				wg.Go(func() {
					<-start
					if _, release, result := task.claimRun(other, true); result == RunStarted {
						runs.Add(1)
						release()
					}
				})
				close(start)
				wg.Wait()
				assert.EqualValues(t, 1, runs.Load(), "exactly one instance runs the tick")

				// the tick stays claimed after a quick run: an instance whose scheduler fires later (another phase of
				// "@every") doesn't run it again, nor does this one
				_, _, result := task.claimRun(other, true)
				assert.Equal(t, RunBusy, result)
				task.Run()
				assert.EqualValues(t, 1, runs.Load())

				// a run by hand doesn't wait for the tick
				assert.Equal(t, RunStarted, task.RunWithUser(context.Background(), &user_model.User{ID: 1, Name: "user1"}, nil))
				assert.EqualValues(t, 2, runs.Load())

				// at shutdown the instance gives its tick up, so a restarted instance runs at start
				releaseTickClaims()
				_, release, result := task.claimRun(other, true)
				require.Equal(t, RunStarted, result)
				release()
			})

			// The tick claim counts from the start of the run: a run longer than the margin before the next tick
			// doesn't make the next tick skip.
			t.Run("LongRun", func(t *testing.T) {
				instances(t, backend)
				var runs atomic.Int32
				var first time.Time
				task := &Task{Name: t.Name() + time.Now().Format(time.RFC3339Nano), config: &BaseConfig{Schedule: "@every 2s"}, fun: func(context.Context, *user_model.User, Config) error {
					if runs.Add(1) == 1 {
						first = time.Now()
						time.Sleep(time.Second) // longer than the 200 ms margin
					}
					return nil
				}}
				task.Run()
				time.Sleep(time.Until(first.Add(2 * time.Second))) // the next tick
				task.Run()
				assert.EqualValues(t, 2, runs.Load())
			})

			t.Run("NotWhileRunningElsewhere", func(t *testing.T) {
				other := instances(t, backend)
				var runs atomic.Int32
				task := newCountingTask(t, "@every 1h", &runs)

				_, release, err := other.Lock(t.Context(), "cron_"+task.Name) // another instance runs it
				require.NoError(t, err)
				task.Run()
				assert.Equal(t, RunBusy, task.StartWithUser(context.Background(), &user_model.User{ID: 1, Name: "user1"}, nil))
				assert.Zero(t, runs.Load(), "neither a scheduled run nor a run by hand starts")
				assert.Zero(t, task.ExecTimes, "and an instance that skips writes no bookkeeping")
				assert.Empty(t, task.Status)
				assert.True(t, task.LastRun.IsZero())

				release()
				task.RunWithUser(context.Background(), &user_model.User{ID: 1, Name: "user1"}, nil)
				assert.EqualValues(t, 1, runs.Load())
				assert.EqualValues(t, 1, task.ExecTimes)
				assert.Equal(t, "finished", task.Status)
			})

			t.Run("HeldWhileRunning", func(t *testing.T) {
				other := instances(t, backend)
				running, finish := make(chan struct{}), make(chan struct{})
				task := &Task{Name: t.Name() + time.Now().Format(time.RFC3339Nano), config: &BaseConfig{Schedule: "@every 1h"}, fun: func(context.Context, *user_model.User, Config) error {
					close(running)
					<-finish
					return nil
				}}
				done := make(chan struct{})
				go func() {
					defer close(done)
					task.RunWithUser(context.Background(), &user_model.User{ID: 1, Name: "user1"}, nil)
				}()
				<-running
				ok, _, _, err := other.TryLock(t.Context(), "cron_"+task.Name)
				require.NoError(t, err)
				assert.False(t, ok, "the run holds its lock while it runs")
				close(finish)
				<-done
				ok, _, release, err := other.TryLock(t.Context(), "cron_"+task.Name)
				require.NoError(t, err)
				assert.True(t, ok, "and releases it when it ends")
				release()
			})
		})
	}
}

// A task that changes only its own process's state runs on every instance.
func TestCronPerInstance(t *testing.T) {
	defer test.MockVariableValue(&setting.Maintenance.Mode, setting.MaintenanceOff)()
	other := instances(t, "memory")
	var runs atomic.Int32
	for _, name := range []string{"reload_log_shipping", "resync_all_sshkeys", "resync_all_sshprincipals"} {
		task := newCountingTask(t, "@every 30s", &runs)
		task.Name = name
		_, release, err := other.Lock(t.Context(), "cron_"+task.Name)
		require.NoError(t, err)
		task.Run()
		task.Run()
		release()
	}
	assert.EqualValues(t, 6, runs.Load())
}

// An instance that died while running a task leaves its locks behind; they expire with their lease, and the next tick
// after that runs.
func TestCronCrashedInstance(t *testing.T) {
	defer test.MockVariableValue(&setting.Maintenance.Mode, setting.MaintenanceOff)()
	client := redisClient(t)
	instances(t, "redis")
	var runs atomic.Int32
	task := newCountingTask(t, "@every 1h", &runs)

	for _, key := range []string{"cron_" + task.Name, "cron_tick_" + task.Name} {
		require.NoError(t, client.Set(t.Context(), "gitdepo:globallock:"+key, "crashed", 500*time.Millisecond).Err())
	}
	task.Run()
	assert.Zero(t, runs.Load(), "the crashed instance's lease still holds")

	require.Eventually(t, func() bool {
		task.Run()
		return runs.Load() == 1
	}, 10*time.Second, 200*time.Millisecond, "the next tick after the lease runs")
}

type failingLocker struct{ globallock.Locker }

func (failingLocker) TryLock(ctx context.Context, _ string) (bool, context.Context, globallock.ReleaseFunc, error) {
	return false, ctx, func() {}, errors.New("redis unreachable")
}

// A task never runs unlocked: when the lock service fails the run is skipped, and the next one runs.
func TestCronSkippedOnLockFailure(t *testing.T) {
	defer test.MockVariableValue(&setting.Maintenance.Mode, setting.MaintenanceOff)()
	var runs atomic.Int32
	task := newCountingTask(t, "@every 1h", &runs)

	var failing globallock.Locker = failingLocker{}
	globallock.Override.Store(&failing)
	task.Run()
	assert.Equal(t, RunUnavailable, task.RunWithUser(context.Background(), &user_model.User{ID: 1, Name: "user1"}, nil))
	assert.Zero(t, runs.Load())

	instances(t, "memory")
	task.Run()
	assert.EqualValues(t, 1, runs.Load(), "the task isn't left marked as running")
}

func TestTickClaim(t *testing.T) {
	at := time.Date(2026, 12, 22, 3, 0, 0, 0, time.Local)
	for schedule, want := range map[string]time.Duration{
		"@every 10m":     9 * time.Minute,            // a tenth of the interval before the next run
		"@every 30s":     27 * time.Second,           //
		"0 3 * * *":      24*time.Hour - time.Minute, // at most a minute before it
		"5 4 * * *":      time.Hour + 4*time.Minute,  // a run at start lasts until shortly before the first tick
		"@midnight":      21*time.Hour - time.Minute, //
		"*/10 * * * * *": 9 * time.Second,            // a schedule with seconds
		"not a schedule": 0,                          // nothing to claim
		"":               0,                          //
	} {
		assert.Equal(t, want, tickClaim(schedule, at), schedule)
	}
	// a scheduler that fires a moment early still claims until shortly before the following tick
	assert.Equal(t, 24*time.Hour+100*time.Millisecond-time.Minute, tickClaim("0 3 * * *", at.Add(-100*time.Millisecond)))
	assert.Equal(t, 9*time.Minute, tickClaim("@every 10m", at.Add(-100*time.Millisecond)))
}
