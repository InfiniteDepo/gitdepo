// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package swagger

import (
	api "forgejo.org/modules/structs"
)

// CodeSearchIndexStatus
// swagger:response CodeSearchIndexStatus
type swaggerResponseCodeSearchIndexStatus struct {
	// in:body
	Body api.CodeSearchIndexStatus `json:"body"`
}

// CodeSearchQueued
// swagger:response CodeSearchQueued
type swaggerResponseCodeSearchQueued struct {
	// in:body
	Body api.CodeSearchQueued `json:"body"`
}
