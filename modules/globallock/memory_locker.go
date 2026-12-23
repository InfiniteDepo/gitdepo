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
	rw    map[string]*memoryRW
}

// memoryRW is a key of RLock and WLock: changed is closed and replaced on every change, which wakes the waiters.
type memoryRW struct {
	readers, waiting int // shared holders, exclusive waiters
	writer           bool
	refs             int // holders and waiters, so the entry goes away once nobody uses it
	changed          chan struct{}
}

// memoryLock holds a token in ch while its key is locked; refs counts the holder and the waiters, so the entry
// goes away once nobody uses it.
type memoryLock struct {
	ch   chan struct{}
	refs int
}

// NewMemoryLocker returns a Locker whose locks hold within this process only.
func NewMemoryLocker() Locker {
	return &memoryLocker{locks: map[string]*memoryLock{}, rw: map[string]*memoryRW{}}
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

// rwChange wakes the waiters of e; l.mu is held.
func (e *memoryRW) rwChange() {
	close(e.changed)
	e.changed = make(chan struct{})
}

// rwEnter returns the entry of key with one more user; l.mu is held.
func (l *memoryLocker) rwEnter(key string) *memoryRW {
	e := l.rw[key]
	if e == nil {
		e = &memoryRW{changed: make(chan struct{})}
		l.rw[key] = e
	}
	e.refs++
	return e
}

// rwLeave drops a user of key's entry; l.mu is held.
func (l *memoryLocker) rwLeave(key string, e *memoryRW) {
	if e.refs--; e.refs == 0 {
		delete(l.rw, key)
	}
}

// rwWait waits for a change of e or for ctx; it returns with l.mu held.
func (l *memoryLocker) rwWait(ctx context.Context, e *memoryRW) error {
	ch := e.changed
	l.mu.Unlock()
	var err error
	select {
	case <-ch:
	case <-ctx.Done():
		err = ctx.Err()
	}
	l.mu.Lock()
	return err
}

func (l *memoryLocker) RLock(ctx context.Context, key string) (context.Context, ReleaseFunc, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.rwEnter(key)
	for e.writer || e.waiting > 0 {
		if err := l.rwWait(ctx, e); err != nil {
			l.rwLeave(key, e)
			return ctx, noRelease, err
		}
	}
	e.readers++
	return l.rwHeld(ctx, key, e, func() { e.readers-- })
}

func (l *memoryLocker) WLock(ctx context.Context, key string) (context.Context, ReleaseFunc, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.rwEnter(key)
	e.waiting++
	for e.writer || e.readers > 0 {
		if err := l.rwWait(ctx, e); err != nil {
			e.waiting--
			e.rwChange()
			l.rwLeave(key, e)
			return ctx, noRelease, err
		}
	}
	e.waiting--
	e.writer = true
	return l.rwHeld(ctx, key, e, func() { e.writer = false })
}

// rwHeld returns the held context and the release of a holder of e, which calls drop under l.mu.
func (l *memoryLocker) rwHeld(ctx context.Context, key string, e *memoryRW, drop func()) (context.Context, ReleaseFunc, error) {
	held, cancel := context.WithCancel(ctx)
	var once sync.Once
	return held, func() {
		once.Do(func() {
			cancel()
			l.mu.Lock()
			defer l.mu.Unlock()
			drop()
			e.rwChange()
			l.rwLeave(key, e)
		})
	}, nil
}
