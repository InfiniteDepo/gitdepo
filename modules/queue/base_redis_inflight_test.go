// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package queue

import (
	"context"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"forgejo.org/modules/setting"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// redisInFlightSettings are the settings of a redis queue of its own on TEST_REDIS_SERVER, whose items may be taken
// again timeout after a process took them.
func redisInFlightSettings(t *testing.T, timeout time.Duration) (string, setting.QueueSettings) {
	host := os.Getenv("TEST_REDIS_SERVER")
	if host == "" {
		t.Skip("TEST_REDIS_SERVER is not set")
	}
	name := "test-in-flight-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	return name, setting.QueueSettings{Type: "redis", Length: 100, ConnStr: "redis://" + host + "/0", BatchLength: 1, MaxWorkers: 1, InFlightTimeout: timeout}
}

// redisProcess is the redis base queue of one process.
func redisProcess(t *testing.T, name string, qs setting.QueueSettings, unique bool) *baseRedis {
	q, err := newBaseRedisGeneric(toBaseConfig(name, qs), unique, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = q.RemoveAll(context.Background()) })
	return q.(*baseRedis)
}

// inFlightCounts reads how many deadlines and items processes took and haven't acknowledged.
func inFlightCounts(ctx context.Context, q *baseRedis) ([]int64, error) {
	return q.client.Eval(ctx, "return {redis.call('ZCARD', KEYS[1]), redis.call('HLEN', KEYS[2])}", q.scriptKeys()[2:]).Int64Slice()
}

// inFlight counts the items processes took and haven't acknowledged.
func inFlight(t *testing.T, q *baseRedis) int64 {
	n, err := inFlightCounts(t.Context(), q)
	require.NoError(t, err)
	assert.Equal(t, n[0], n[1], "every deadline has its item")
	return n[0]
}

// inFlightCount is inFlight for assert.Eventually conditions, which must not stop the test (-1 on an error).
func inFlightCount(q *baseRedis) int64 {
	n, err := inFlightCounts(context.Background(), q)
	if err != nil || n[0] != n[1] {
		return -1
	}
	return n[0]
}

// popAck pops with a deadline, so a test whose item is missing fails instead of waiting for it forever.
func popAck(t *testing.T, q *baseRedis) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	return q.popItemAck(ctx)
}

// A process that takes an item and dies before it is done doesn't lose it: after the in-flight timeout another process
// puts it back and handles it, once.
func TestRedisQueueReclaimsItemOfDeadProcess(t *testing.T) {
	name, qs := redisInFlightSettings(t, 300*time.Millisecond)
	ctx := t.Context()
	for _, unique := range []bool{false, true} {
		t.Run("unique="+strconv.FormatBool(unique), func(t *testing.T) {
			dead := redisProcess(t, name, qs, unique)
			alive := redisProcess(t, name, qs, unique)

			require.NoError(t, dead.PushItem(ctx, []byte("item")))
			data, ack, err := popAck(t, dead)
			require.NoError(t, err)
			assert.Equal(t, "item", string(data))
			assert.NotEmpty(t, ack)
			// the process dies here: nobody acknowledges the item

			n, err := alive.reclaim(ctx)
			require.NoError(t, err)
			assert.Zero(t, n, "not before its deadline")
			assert.EqualValues(t, 1, inFlight(t, alive))

			time.Sleep(350 * time.Millisecond)
			n, err = alive.reclaim(ctx)
			require.NoError(t, err)
			assert.Equal(t, 1, n)
			assert.Zero(t, inFlight(t, alive))
			has, err := alive.HasItem(ctx, []byte("item"))
			require.NoError(t, err)
			assert.Equal(t, unique, has, "waiting again, in the unique set too")

			data, ack2, err := popAck(t, alive)
			require.NoError(t, err)
			assert.Equal(t, "item", string(data))
			require.NoError(t, alive.ackItems(ctx, ack2))

			time.Sleep(350 * time.Millisecond)
			n, err = alive.reclaim(ctx)
			require.NoError(t, err)
			assert.Zero(t, n, "handled once: nothing comes back")
			require.NoError(t, dead.ackItems(ctx, ack), "a late acknowledgement of the reclaimed copy changes nothing")
			l, err := alive.Len(ctx)
			require.NoError(t, err)
			assert.Zero(t, l)
			assert.Zero(t, inFlight(t, alive))
		})
	}
}

// In a unique queue, a reclaimed item that is waiting again already isn't queued twice.
func TestRedisUniqueQueueReclaimDoesNotDuplicate(t *testing.T) {
	name, qs := redisInFlightSettings(t, 300*time.Millisecond)
	ctx := t.Context()
	dead := redisProcess(t, name, qs, true)
	alive := redisProcess(t, name, qs, true)

	require.NoError(t, dead.PushItem(ctx, []byte("item")))
	_, _, err := popAck(t, dead)
	require.NoError(t, err)
	// pushed again while the dead process had it: it waits
	require.NoError(t, alive.PushItem(ctx, []byte("item")))

	time.Sleep(350 * time.Millisecond)
	n, err := alive.reclaim(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "the waiting copy runs; the taken one is only forgotten")
	l, err := alive.Len(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, l)
	assert.Zero(t, inFlight(t, alive))
	require.ErrorIs(t, alive.PushItem(ctx, []byte("item")), ErrAlreadyInQueue)

	// reclaimed while nothing waits: a later push of the same item is the duplicate
	_, ack, err := popAck(t, alive)
	require.NoError(t, err)
	_ = ack // this process dies too
	time.Sleep(350 * time.Millisecond)
	n, err = alive.reclaim(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.ErrorIs(t, alive.PushItem(ctx, []byte("item")), ErrAlreadyInQueue)
	l, err = alive.Len(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, l)
}

// A WorkerPoolQueue acknowledges what it handled and what its handler handed back, and reclaims the items of a dead
// process: every item is handled as often as the handler asks, never again after.
func TestWorkerPoolQueueRedisReclaim(t *testing.T) {
	name, qs := redisInFlightSettings(t, 300*time.Millisecond)
	old := unhandledItemRequeueDuration.Load()
	unhandledItemRequeueDuration.Store(0)
	defer unhandledItemRequeueDuration.Store(old)

	dead := redisProcess(t, name, qs, true)
	require.NoError(t, dead.PushItem(t.Context(), []byte(`"of the dead"`)))
	_, _, err := popAck(t, dead)
	require.NoError(t, err) // and it dies

	var mu sync.Mutex
	handled := map[string]int{}
	handler := func(items ...string) (unhandled []string) {
		mu.Lock()
		defer mu.Unlock()
		for _, it := range items {
			handled[it]++
			if it == "handed back" && handled[it] == 1 {
				unhandled = append(unhandled, it)
			}
		}
		return unhandled
	}
	q, err := newWorkerPoolQueueForTest(name, qs, handler, true)
	require.NoError(t, err)
	stop := runWorkerPoolQueue(q)
	defer stop()
	require.NoError(t, q.Push("plain"))
	require.NoError(t, q.Push("handed back"))

	want := map[string]int{"of the dead": 1, "plain": 1, "handed back": 2}
	assert.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return assert.ObjectsAreEqual(want, handled)
	}, 10*time.Second, 20*time.Millisecond)
	assert.Eventually(t, func() bool { return inFlightCount(dead) == 0 }, 5*time.Second, 20*time.Millisecond, "all acknowledged")

	time.Sleep(700 * time.Millisecond) // past the timeout twice: the queue reclaims meanwhile
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, want, handled, "none handled again")
}
