// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package swagger

import (
	api "forgejo.org/modules/structs"
)

// RepoBundleList
// swagger:response RepoBundleList
type swaggerResponseRepoBundleList struct {
	// in:body
	Body []api.RepoBundle `json:"body"`
}

// ProjectRepoBundleRestoreReport
// swagger:response ProjectRepoBundleRestoreReport
type swaggerResponseProjectRepoBundleRestoreReport struct {
	// in:body
	Body api.ProjectRepoBundleRestoreReport `json:"body"`
}
