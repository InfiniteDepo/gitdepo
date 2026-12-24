// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package swagger

// PullExportDocument is a versioned JSON document of a repository's pull requests (format gitdepo.pull-requests)
// swagger:response PullExportDocument
type swaggerResponsePullExportDocument struct {
	// in:body
	Body map[string]any `json:"body"`
}

// PullImportReport says which pull requests were restored, which numbers were skipped and which users became ghosts
// swagger:response PullImportReport
type swaggerResponsePullImportReport struct {
	// in:body
	Body map[string]any `json:"body"`
}

// SecretPurgeReport lists each step of a purge and whether every object is gone
// swagger:response SecretPurgeReport
type swaggerResponseSecretPurgeReport struct {
	// in:body
	Body map[string]any `json:"body"`
}
