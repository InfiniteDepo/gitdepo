// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package globallock

import (
	"context"
	"sync"
)

type memoryLocker struct {
	mu    sync.Mutex
	locks map[string]*memoryLock
}

// memoryLock holds a token in ch while its key is locked; refs counts the holder and the waiters, so the entry
// goes away once nobody uses it.
type memoryLock struct {
	ch   chan struct{}
	refs int
}

// NewMemoryLocker returns a Locker whose locks hold within this process only.
func NewMemoryLocker() Locker {
	return &memoryLocker{locks: map[string]*memoryLock{}}
}

func (l *memoryLocker) get(key string) *memoryLock {
	l.mu.Lock()
	defer l.mu.Unlock()
	m := l.locks[key]
	if m == nil {
		m = &memoryLock{ch: make(chan struct{}, 1)}
		l.locks[key] = m
	}
	m.refs++
	return m
}

func (l *memoryLocker) put(key string, m *memoryLock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if m.refs--; m.refs == 0 {
		delete(l.locks, key)
	}
}

func (l *memoryLocker) Lock(ctx context.Context, key string) (context.Context, ReleaseFunc, error) {
	if err := ctx.Err(); err != nil {
		return ctx, noRelease, err
	}
	m := l.get(key)
	select {
	case m.ch <- struct{}{}:
		held, release := l.held(ctx, key, m)
		return held, release, nil
	case <-ctx.Done():
		l.put(key, m)
		return ctx, noRelease, ctx.Err()
	}
}

func (l *memoryLocker) TryLock(ctx context.Context, key string) (bool, context.Context, ReleaseFunc, error) {
	if err := ctx.Err(); err != nil {
		return false, ctx, noRelease, err
	}
	m := l.get(key)
	select {
	case m.ch <- struct{}{}:
		held, release := l.held(ctx, key, m)
		return true, held, release, nil
	default:
		l.put(key, m)
		return false, ctx, noRelease, nil
	}
}

func (l *memoryLocker) held(ctx context.Context, key string, m *memoryLock) (context.Context, ReleaseFunc) {
	held, cancel := context.WithCancel(ctx)
	var once sync.Once
	return held, func() {
		once.Do(func() {
			cancel()
			<-m.ch
			l.put(key, m)
		})
	}
}
