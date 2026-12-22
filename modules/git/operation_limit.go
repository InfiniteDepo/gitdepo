// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"forgejo.org/modules/setting"

	"golang.org/x/sync/semaphore"
)

// ErrServerBusy is returned by AcquireOperation when no slot became free within setting.Git.OperationQueueTimeout.
var ErrServerBusy = errors.New("too many git operations are running")

// OperationRetryAfter is the Retry-After value, in seconds, sent with a refusal because of ErrServerBusy.
const OperationRetryAfter = 10

// OperationsInFlight counts the git operations holding a slot (a metric; not counted while the limit is off).
var OperationsInFlight atomic.Int64

// OperationsRefused counts the git operations refused with ErrServerBusy since the process started (a metric).
var OperationsRefused atomic.Int64

type holderSlots struct {
	sem  *semaphore.Weighted
	refs int
}

var (
	operationMu   sync.Mutex
	operationSem  *semaphore.Weighted
	operationSize int
	holders       = map[string]*holderSlots{}
)

// HolderCap is how many of n slots one holder may use at once: a quarter, at least one.
func HolderCap(n int) int {
	return max(1, n/4)
}

func operationSemaphore(n int) *semaphore.Weighted {
	operationMu.Lock()
	defer operationMu.Unlock()
	if operationSem == nil || operationSize != n {
		operationSem, operationSize = semaphore.NewWeighted(int64(n)), n
		holders = map[string]*holderSlots{}
	}
	return operationSem
}

// holderSemaphore returns the holder's semaphore and a function to call once the caller is done with it, so that
// the map only keeps holders that are waiting for or holding a slot.
func holderSemaphore(n int, holder string) (*semaphore.Weighted, func()) {
	operationMu.Lock()
	defer operationMu.Unlock()
	h := holders[holder]
	if h == nil {
		h = &holderSlots{sem: semaphore.NewWeighted(int64(HolderCap(n)))}
		holders[holder] = h
	}
	h.refs++
	m := holders
	return h.sem, func() {
		operationMu.Lock()
		defer operationMu.Unlock()
		if h.refs--; h.refs == 0 && m[holder] == h {
			delete(m, holder)
		}
	}
}

// AcquireOperation takes one of the setting.Git.MaxConcurrentOperations slots for a clone, fetch or push, waiting at
// most setting.Git.OperationQueueTimeout. holder names who asks ("user:<id>", "ip:<addr>", ...): one holder gets at
// most HolderCap slots at once, so a few idle sessions of one user or address can't take every slot. The caller must
// call release when the operation ends; calling it again does nothing. It returns ErrServerBusy when no slot became
// free in time, and the context's error when ctx ended first.
func AcquireOperation(ctx context.Context, holder string) (release func(), err error) {
	n := setting.Git.MaxConcurrentOperations
	if n <= 0 {
		return func() {}, nil
	}
	sem := operationSemaphore(n)
	hsem, done := holderSemaphore(n, holder)
	waitCtx, cancel := context.WithTimeout(ctx, setting.Git.OperationQueueTimeout)
	defer cancel()
	if err := hsem.Acquire(waitCtx, 1); err != nil {
		done()
		return nil, waitError(ctx)
	}
	if err := sem.Acquire(waitCtx, 1); err != nil {
		hsem.Release(1)
		done()
		return nil, waitError(ctx)
	}
	OperationsInFlight.Add(1)
	return sync.OnceFunc(func() {
		OperationsInFlight.Add(-1)
		sem.Release(1)
		hsem.Release(1)
		done()
	}), nil
}

func waitError(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	OperationsRefused.Add(1)
	return ErrServerBusy
}

// OperationsFull reports whether every slot is taken right now, without waiting or taking one (so two callers
// checking at once never see each other's check). Ref discovery uses it to refuse early with a message git shows, so a
// clone queues only once.
func OperationsFull() bool {
	n := setting.Git.MaxConcurrentOperations
	if n <= 0 || OperationsInFlight.Load() < int64(n) {
		return false
	}
	OperationsRefused.Add(1)
	return true
}
