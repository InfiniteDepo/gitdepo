// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package audit

import lru "github.com/hashicorp/golang-lru/v2"

// AnotherInstance forgets what this process saw and counts, but keeps the shared claims: the process then acts like
// another instance of a cluster.
func AnotherInstance() {
	c, _ := lru.New[string, struct{}](SeenCap)
	seen.Store(c)
	agg.Lock()
	agg.buckets, agg.overflow = map[string]*aggBucket{}, map[string]*aggBucket{}
	agg.windowStart, agg.firstWrites = 0, 0
	agg.Unlock()
}

// ClaimFirstEvent is the claim of the first event of an aggregation window.
var ClaimFirstEvent = &claimFirstEvent
