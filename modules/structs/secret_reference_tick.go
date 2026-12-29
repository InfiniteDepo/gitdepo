// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

import "time"

// SecretReferenceTick releases an Actions secret that is read from a key vault to one job of a workflow file
// swagger:model
type SecretReferenceTick struct {
	// path of the workflow file, such as .forgejo/workflows/deploy.yml
	Workflow string `json:"workflow"`
	// ID of the job in the workflow file
	Job string `json:"job"`
	// ID of the secret
	SecretID int64 `json:"secret_id"`
	// ID of the user who ticked it
	TickedByID int64 `json:"ticked_by_id"`
	// swagger:strfmt date-time
	Created time.Time `json:"created_at"`
}

// SecretReferenceTickOption names the cell to tick or untick
// swagger:model
type SecretReferenceTickOption struct {
	// path of the workflow file on the default branch
	// required: true
	Workflow string `json:"workflow" binding:"Required"`
	// ID of the job in the workflow file
	// required: true
	Job string `json:"job" binding:"Required"`
	// ID of the secret: a reference of the repository, its project or its organization
	// required: true
	SecretID int64 `json:"secret_id" binding:"Required"`
}
