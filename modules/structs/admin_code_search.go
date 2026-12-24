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
