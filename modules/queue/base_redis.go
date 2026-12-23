// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package queue

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"forgejo.org/modules/graceful"
	"forgejo.org/modules/log"
	"forgejo.org/modules/nosql"

	"github.com/redis/go-redis/v9"
)

// A redis queue is a list of waiting items, for a unique queue a set of the waiting items, and the items being handled:
// a hash from a random ack to the item and a sorted set of the acks by deadline (unix milliseconds). Popping moves an
// item from the list to the hash at once (popScript), so an item is never only in a process's memory: when its process
// dies before it acks the item, reclaimScript puts it back after the deadline; while it is handled, renewScript moves
// the deadline on. Deadlines come from the redis server's clock (TIME), never a process's. The in-flight keys have the
// list's name as their hash tag (redisKey), and on Redis Cluster the unique set too, so the scripts work there.
type baseRedis struct {
	client   nosql.RedisClient
	isUnique bool
	cluster  bool // a Redis Cluster connection: the unique set is in the list's hash slot
	cfg      *BaseConfig
	prefix   string

	inFlightTimeout time.Duration
	lastReclaim     atomic.Int64 // unix nanoseconds of the last reclaim by this process

	mu sync.Mutex // the old implementation is not thread-safe, the queue operation and set operation should be protected together
}

var (
	_ baseQueue = (*baseRedis)(nil)
	_ ackQueue  = (*baseRedis)(nil)
)

// defaultInFlightTimeout is how long an item may be handled before another process may handle it again, when
// [queue] IN_FLIGHT_TIMEOUT is not set.
const defaultInFlightTimeout = 10 * time.Minute

// reclaimInterval is how often each process puts back the items whose deadline passed (at most a tenth of the timeout).
var reclaimInterval = 30 * time.Second

// reclaimBatch is the most items one reclaim puts back; the next one takes the rest.
const reclaimBatch = 100

// redisNowMs is the redis server's time in unix milliseconds, for the scripts.
const redisNowMs = `
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
`

// popScript pops the first waiting item and, with an ack (ARGV[1]), keeps it for ARGV[2] milliseconds.
// KEYS: list, set, deadlines, items. ARGV[3] is "1" for a unique queue.
const popScript = redisNowMs + `
local data = redis.call('LPOP', KEYS[1])
if not data then return false end
if ARGV[3] == '1' then redis.call('SREM', KEYS[2], data) end
if ARGV[1] ~= '' then
	redis.call('HSET', KEYS[4], ARGV[1], data)
	redis.call('ZADD', KEYS[3], now + tonumber(ARGV[2]), ARGV[1])
end
return data
`

// ackScript forgets the popped items whose acks are ARGV. KEYS: deadlines, items.
const ackScript = `
for _, ack in ipairs(ARGV) do
	redis.call('ZREM', KEYS[1], ack)
	redis.call('HDEL', KEYS[2], ack)
end
return 0
`

// renewScript moves the deadline of the items whose acks are ARGV[2:] to ARGV[1] milliseconds from now; an item that
// was reclaimed already stays reclaimed (XX). KEYS: deadlines.
const renewScript = redisNowMs + `
local deadline = now + tonumber(ARGV[1])
for i = 2, #ARGV do
	redis.call('ZADD', KEYS[1], 'XX', deadline, ARGV[i])
end
return 0
`

// reclaimScript puts back at the front of the list up to ARGV[2] items whose deadline passed; in a unique queue
// (ARGV[1] "1") an item that is waiting already is only forgotten. It returns the number put back.
// KEYS: list, set, deadlines, items.
const reclaimScript = redisNowMs + `
local acks = redis.call('ZRANGEBYSCORE', KEYS[3], '-inf', now, 'LIMIT', 0, tonumber(ARGV[2]))
local n = 0
for _, ack in ipairs(acks) do
	local data = redis.call('HGET', KEYS[4], ack)
	redis.call('ZREM', KEYS[3], ack)
	redis.call('HDEL', KEYS[4], ack)
	if data and (ARGV[1] ~= '1' or redis.call('SADD', KEYS[2], data) == 1) then
		redis.call('LPUSH', KEYS[1], data)
		n = n + 1
	end
end
return n
`

func newBaseRedisGeneric(cfg *BaseConfig, unique bool, client nosql.RedisClient) (baseQueue, error) {
	if client == nil {
		client = nosql.GetManager().GetRedisClient(cfg.ConnStr)
	}

	prefix := ""
	uri := nosql.ToRedisURI(cfg.ConnStr)

	for key, value := range uri.Query() {
		switch key {
		case "prefix":
			if len(value) > 0 {
				prefix = value[0]

				// As we are not checking any other values, if we found this one, we can
				// exit from the loop.
				// If a new key check is required, remove this break.
				break
			}
		}
	}

	var err error
	for range 10 {
		err = client.Ping(graceful.GetManager().ShutdownContext()).Err()
		if err == nil {
			break
		}
		log.Warn("Redis is not ready, waiting for 1 second to retry: %v", err)
		time.Sleep(time.Second)
	}
	if err != nil {
		return nil, err
	}

	timeout := cfg.InFlightTimeout
	if timeout <= 0 {
		timeout = defaultInFlightTimeout
	}
	cluster := strings.Contains(uri.Scheme, "cluster")
	return &baseRedis{cfg: cfg, client: client, isUnique: unique, cluster: cluster, prefix: prefix, inFlightTimeout: timeout}, nil
}

func newBaseRedisSimple(cfg *BaseConfig) (baseQueue, error) {
	return newBaseRedisGeneric(cfg, false, nil)
}

func newBaseRedisUnique(cfg *BaseConfig) (baseQueue, error) {
	return newBaseRedisGeneric(cfg, true, nil)
}

func (q *baseRedis) prefixedName(name string) string {
	return q.prefix + name
}

// redisKey is the key of the queue's list, or with a suffix another key of the queue in the same hash slot: the
// suffix follows the list's name as a hash tag, unless the name holds a hash tag already.
func (q *baseRedis) redisKey(suffix string) string {
	list := q.prefixedName(q.cfg.QueueFullName)
	if suffix == "" {
		return list
	}
	if i := strings.IndexByte(list, '{'); i >= 0 && strings.IndexByte(list[i+1:], '}') > 0 {
		return list + suffix
	}
	return "{" + list + "}" + suffix
}

// setKey is the set of the waiting items of a unique queue. It keeps its old name unless on Redis Cluster, where the
// scripts need it in the list's hash slot: a process of the previous version still pops with SREM on the old name.
func (q *baseRedis) setKey() string {
	if !q.cluster {
		return q.prefixedName(q.cfg.SetFullName)
	}
	return q.redisKey(strings.TrimPrefix(q.cfg.SetFullName, q.cfg.QueueFullName))
}

// scriptKeys are the keys of popScript and reclaimScript: list, set, deadlines, items.
func (q *baseRedis) scriptKeys() []string {
	return []string{q.redisKey(""), q.setKey(), q.redisKey("_in_flight_deadlines"), q.redisKey("_in_flight_items")}
}

func (q *baseRedis) uniqueArg() string {
	if q.isUnique {
		return "1"
	}
	return "0"
}

func (q *baseRedis) PushItem(ctx context.Context, data []byte) error {
	return backoffErr(ctx, backoffBegin, backoffUpper, time.After(pushBlockTime), func() (retry bool, err error) {
		q.mu.Lock()
		defer q.mu.Unlock()

		cnt, err := q.client.LLen(ctx, q.redisKey("")).Result()
		if err != nil {
			return false, err
		}
		if int(cnt) >= q.cfg.Length {
			return true, nil
		}

		if q.isUnique {
			added, err := q.client.SAdd(ctx, q.setKey(), data).Result()
			if err != nil {
				return false, err
			}
			if added == 0 {
				return false, ErrAlreadyInQueue
			}
		}
		return false, q.client.RPush(ctx, q.redisKey(""), data).Err()
	})
}

// PopItem pops an item without keeping it: the WorkerPoolQueue pops with popItemAck.
func (q *baseRedis) PopItem(ctx context.Context) ([]byte, error) {
	data, _, err := q.pop(ctx, false)
	return data, err
}

func (q *baseRedis) popItemAck(ctx context.Context) ([]byte, string, error) {
	return q.pop(ctx, true)
}

func (q *baseRedis) pop(ctx context.Context, keep bool) ([]byte, string, error) {
	var ack string
	data, err := backoffRetErr(ctx, backoffBegin, backoffUpper, infiniteTimerC, func() (retry bool, data []byte, err error) {
		q.maybeReclaim(ctx)
		q.mu.Lock()
		defer q.mu.Unlock()

		ack = ""
		if keep {
			b := make([]byte, 16)
			_, _ = rand.Read(b)
			ack = hex.EncodeToString(b)
		}
		text, err := q.client.Eval(ctx, popScript, q.scriptKeys(), ack, q.inFlightTimeout.Milliseconds(), q.uniqueArg()).Text()
		if err == redis.Nil {
			return true, nil, nil
		}
		if err != nil {
			return true, nil, nil
		}
		return false, []byte(text), nil
	})
	if data == nil {
		ack = ""
	}
	return data, ack, err
}

func (q *baseRedis) ackItems(ctx context.Context, acks ...string) error {
	if len(acks) == 0 {
		return nil
	}
	args := make([]any, len(acks))
	for i, a := range acks {
		args[i] = a
	}
	keys := q.scriptKeys()
	return q.client.Eval(ctx, ackScript, keys[2:], args...).Err()
}

// renewItems moves the deadline of items that are still being handled to IN_FLIGHT_TIMEOUT from now.
func (q *baseRedis) renewItems(ctx context.Context, acks ...string) error {
	if len(acks) == 0 {
		return nil
	}
	args := make([]any, 0, len(acks)+1)
	args = append(args, q.inFlightTimeout.Milliseconds())
	for _, a := range acks {
		args = append(args, a)
	}
	return q.client.Eval(ctx, renewScript, q.scriptKeys()[2:3], args...).Err()
}

func (q *baseRedis) itemTimeout() time.Duration {
	return q.inFlightTimeout
}

// reclaim puts back the items whose deadline passed: their process died, or is handling them for longer than
// IN_FLIGHT_TIMEOUT. Any process may run it at any time.
func (q *baseRedis) reclaim(ctx context.Context) (int, error) {
	n, err := q.client.Eval(ctx, reclaimScript, q.scriptKeys(), q.uniqueArg(), reclaimBatch).Int()
	if n > 0 {
		log.Warn("Queue %q: %d items whose handling didn't finish in %v are queued again", q.cfg.ManagedName, n, q.inFlightTimeout)
	}
	return n, err
}

// maybeReclaim reclaims at most once per reclaimInterval (and a tenth of the timeout) in this process.
func (q *baseRedis) maybeReclaim(ctx context.Context) {
	now := time.Now().UnixNano()
	last := q.lastReclaim.Load()
	if now-last < int64(min(reclaimInterval, q.inFlightTimeout/10)) || !q.lastReclaim.CompareAndSwap(last, now) {
		return
	}
	if _, err := q.reclaim(ctx); err != nil && ctx.Err() == nil {
		log.Error("Queue %q: reclaim items: %v", q.cfg.ManagedName, err)
	}
}

func (q *baseRedis) HasItem(ctx context.Context, data []byte) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.isUnique {
		return false, nil
	}
	return q.client.SIsMember(ctx, q.setKey(), data).Result()
}

func (q *baseRedis) Len(ctx context.Context) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	cnt, err := q.client.LLen(ctx, q.redisKey("")).Result()
	return int(cnt), err
}

func (q *baseRedis) Close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.client.Close()
}

func (q *baseRedis) RemoveAll(ctx context.Context) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	keys := q.scriptKeys()
	c1 := q.client.Del(ctx, keys[0], keys[2], keys[3])
	// the "set" must be cleared after the "list" because there is no transaction.
	// it's better to have duplicate items than losing items.
	c2 := q.client.Del(ctx, keys[1])
	if c1.Err() != nil {
		return c1.Err()
	}
	if c2.Err() != nil {
		return c2.Err()
	}
	return nil // actually, checking errors doesn't make sense here because the state could be out-of-sync
}
