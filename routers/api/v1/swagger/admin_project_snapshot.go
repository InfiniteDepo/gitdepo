// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package swagger

import (
	api "forgejo.org/modules/structs"
)

// ProjectSnapshot
// swagger:response ProjectSnapshot
type swaggerResponseProjectSnapshot struct {
	// in:body
	Body api.ProjectSnapshot `json:"body"`
}

// ProjectSnapshotList
// swagger:response ProjectSnapshotList
type swaggerResponseProjectSnapshotList struct {
	// in:body
	Body []api.ProjectSnapshot `json:"body"`
}

// ProjectRestoreRun
// swagger:response ProjectRestoreRun
type swaggerResponseProjectRestoreRun struct {
	// in:body
	Body api.ProjectRestoreRun `json:"body"`
}

// ProjectRestoreRunList
// swagger:response ProjectRestoreRunList
type swaggerResponseProjectRestoreRunList struct {
	// in:body
	Body []api.ProjectRestoreRun `json:"body"`
}
