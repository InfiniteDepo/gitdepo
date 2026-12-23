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

// FetchLimits is a per-process token bucket and running count per user, so naming client IDs can't make gitdepo
// fetch without bound on someone's behalf.
type FetchLimits struct {
	mu    sync.Mutex
	users map[int64]*userFetchState
}

type userFetchState struct {
	tokens  float64
	last    time.Time
	running int
}

// UserFetches holds the limits of every user; tests replace it to start from none.
var UserFetches = &FetchLimits{}

// take claims a fetch for the user at now; release ends it.
func (l *FetchLimits) take(userID int64, now time.Time) (release func(), err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.users == nil {
		l.users = map[int64]*userFetchState{}
	}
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
func (l *FetchLimits) sweep(now time.Time) {
	for id, st := range l.users {
		if st.running == 0 && st.tokens+float64(now.Sub(st.last))/float64(fetchRefill) >= fetchBurst {
			delete(l.users, id)
		}
	}
}
