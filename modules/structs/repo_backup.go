// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

// SecretPurgeOption options for removing objects rewritten out of a repository's history
type SecretPurgeOption struct {
	// Full IDs of the commits or blobs to remove; at most 1000
	// required: true
	Objects []string `json:"objects" binding:"Required"`
	// Only report what the purge would do. Defaults to true: set it to false to purge.
	DryRun *bool `json:"dry_run"`
	// Also drop the repository's export chains
	DropExportChains bool `json:"drop_export_chains"`
}
