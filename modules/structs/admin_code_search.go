// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

// CodeSearchIndexStatus is the state of the code search index
type CodeSearchIndexStatus struct {
	// the indexer type: bleve, elasticsearch or zoekt
	Type string `json:"type"`
	// whether the indexer answers
	Available bool `json:"available"`
	// repositories that are not empty and not in the trash
	Repositories int64 `json:"repositories"`
	// repositories indexed at a commit
	Indexed int64 `json:"indexed"`
	// repositories waiting in the queue of the instance that answered (-1 if unknown)
	Queued int `json:"queued"`
	// repositories deleted or in the trash whose documents are still to drop
	Orphans int64 `json:"orphans"`
}

// CodeSearchQueued is the number of repositories a code search reindex or purge queued
type CodeSearchQueued struct {
	Queued int `json:"queued"`
}

// CodeSearchIndexSet is the state of an index set of the search pods
type CodeSearchIndexSet struct {
	Name string `json:"name"`
	// idle (empty), active (searched), clearing (being emptied), rebuilding or standby (complete, not searched)
	State string `json:"state"`
	// the number of search pods of the set
	Pods int `json:"pods"`
	// whether a rebuild is still queueing repositories
	Queueing bool `json:"queueing"`
	// repositories still to index into the set while it is rebuilding or on standby
	Pending int64 `json:"pending"`
	// whether search can switch to the set
	Ready bool `json:"ready"`
	// whether no action is possible on the set until its background work is done
	Busy bool `json:"busy"`
}

// CodeSearchIndexSets are the index sets of the search pods
type CodeSearchIndexSets struct {
	// the sets, empty unless two are configured
	Sets []*CodeSearchIndexSet `json:"sets"`
	// search pods are configured but none of their sets is active, so nothing can be searched
	NoActiveSet bool `json:"no_active_set"`
}
