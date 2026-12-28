// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

import "time"

// ActionSecureFile is the metadata of an Actions secure file; its content is never returned.
// swagger:model
type ActionSecureFile struct {
	// the file's name
	Name        string `json:"name"`
	Description string `json:"description"`
	// size in bytes
	Size int64 `json:"size"`
	// SHA-256 of the content, hex encoded
	SHA256 string `json:"sha256"`
	// ID of the user who uploaded the current content
	UploadedByID int64 `json:"uploaded_by_id"`
	// swagger:strfmt date-time
	Created time.Time `json:"created_at"`
	// swagger:strfmt date-time
	Updated time.Time `json:"updated_at"`
	// when a job last downloaded it; absent if never
	// swagger:strfmt date-time
	LastUsed *time.Time `json:"last_used_at,omitempty"`
}
