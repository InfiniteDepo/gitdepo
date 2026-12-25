// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package swagger

import (
	api "forgejo.org/modules/structs"
)

// Blame
// swagger:response Blame
type swaggerBlame struct {
	// in:body
	Body api.Blame `json:"body"`
}

// CommitAncestry
// swagger:response CommitAncestry
type swaggerCommitAncestry struct {
	// in:body
	Body api.CommitAncestry `json:"body"`
}

// MergeBase
// swagger:response MergeBase
type swaggerMergeBase struct {
	// in:body
	Body api.MergeBase `json:"body"`
}

// FileContentsBatch
// swagger:response FileContentsBatch
type swaggerFileContentsBatch struct {
	// in:body
	Body api.FileContentsBatch `json:"body"`
}
