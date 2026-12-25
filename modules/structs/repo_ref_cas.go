// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package structs

// UpdateGitRefOption creates, moves or deletes a branch or tag only while it points at an expected SHA
type UpdateGitRefOption struct {
	// the full SHA the ref must point at now; empty or the zero ID: the ref must not exist (create)
	OldSHA string `json:"old_sha"`
	// the full SHA to point the ref at; empty or the zero ID deletes the ref
	NewSHA string `json:"new_sha"`
}

// GitRefConflict is the answer when a ref is not at the expected SHA
type GitRefConflict struct {
	Message string `json:"message"`
	// the SHA the ref points at now, empty when it does not exist
	CurrentSHA string `json:"current_sha"`
}
