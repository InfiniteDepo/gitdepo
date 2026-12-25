// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package swagger

import (
	api "forgejo.org/modules/structs"
)

// GitRefConflict
// swagger:response GitRefConflict
type swaggerResponseGitRefConflict struct {
	// in:body
	Body api.GitRefConflict `json:"body"`
}
