// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package clientmetadata

import (
	"sync"
	"time"
)

const (
	// fetchBurst documents a user may have fetched at once, refilled at fetchRefill each.
	fetchBurst  = 10
	fetchRefill = 6 * time.Second
	// maxRunningFetches is the most fetches of one user at the same time.
	maxRunningFetches = 2
	// maxTrackedUsers bounds the table; idle users are dropped first.
	maxTrackedUsers = 10000
)

// ErrTooManyFetches is the error of a user who asked for too many documents; it is no fault of the document.
var ErrTooManyFetches = invalid("too many client metadata documents were fetched for you: try again in a minute")

// fetchLimits is a per-process token bucket and running count per user, so naming client IDs can't make gitdepo
// fetch without bound on someone's behalf.
type fetchLimits struct {
	mu    sync.Mutex
	users map[int64]*userFetchState
}

type userFetchState struct {
	tokens  float64
	last    time.Time
	running int
}

var userFetches = &fetchLimits{users: map[int64]*userFetchState{}}

// take claims a fetch for the user at now; release ends it.
func (l *fetchLimits) take(userID int64, now time.Time) (release func(), err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.users[userID]
	if st == nil {
		if len(l.users) >= maxTrackedUsers {
			l.sweep(now)
		}
		st = &userFetchState{tokens: fetchBurst, last: now}
		l.users[userID] = st
	}
	st.tokens = min(fetchBurst, st.tokens+float64(now.Sub(st.last))/float64(fetchRefill))
	st.last = now
	if st.running >= maxRunningFetches || st.tokens < 1 {
		return nil, ErrTooManyFetches
	}
	st.tokens--
	st.running++
	return func() {
		l.mu.Lock()
		st.running--
		l.mu.Unlock()
	}, nil
}

// sweep drops the users with no running fetch and a full bucket.
func (l *fetchLimits) sweep(now time.Time) {
	for id, st := range l.users {
		if st.running == 0 && st.tokens+float64(now.Sub(st.last))/float64(fetchRefill) >= fetchBurst {
			delete(l.users, id)
		}
	}
}

// ResetFetchLimits forgets every user's fetches, for tests.
func ResetFetchLimits() {
	userFetches.mu.Lock()
	clear(userFetches.users)
	userFetches.mu.Unlock()
}
