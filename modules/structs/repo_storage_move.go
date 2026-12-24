// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

import "time"

// RepoStorageMove is a move of a repository to another storage location (share)
type RepoStorageMove struct {
	ID int64 `json:"id"`
	// waiting, queued, copying, cancelling, cutover (active); done, failed, cancelled, rolled_back
	State string `json:"state"`
	// the project whose move to another organization queued this move (it waits for a slot first)
	ProjectID   int64  `json:"project_id,omitempty"`
	SourceShare string `json:"source_share"`
	TargetShare string `json:"target_share"`
	// the move this one rolls back, if any
	RollbackOf int64 `json:"rollback_of,omitempty"`
	// the repository refuses changes of its git data until the move ends
	ReadOnly bool `json:"read_only"`
	// fetches into the target so far
	Rounds int `json:"rounds"`
	// size of the copy so far, with the wiki, in bytes
	BytesCopied int64 `json:"bytes_copied"`
	// why the move failed; only site admins get the reason, which can name paths of the server
	Error string `json:"error,omitempty"`
	// swagger:strfmt date-time
	Created time.Time `json:"created_at"`
	// swagger:strfmt date-time
	Updated time.Time `json:"updated_at"`
	// swagger:strfmt date-time
	Finished *time.Time `json:"finished_at,omitempty"`
	// when the kept old copy of a done move is removed; a rollback is possible until then
	// swagger:strfmt date-time
	RetainUntil *time.Time `json:"retain_until,omitempty"`
}

// CreateRepoStorageMoveOption options to move a repository to another storage location
type CreateRepoStorageMoveOption struct {
	// share to move the repository to: p-<project ID>, o-<organization ID>-direct or u-<user ID>
	// required: true
	TargetShare string `json:"target_share" binding:"Required"`
	// refuse pushes, merges and other changes of the repository's git data until the move ends (comments and reviews
	// still work); the copy is faster then
	ReadOnly bool `json:"read_only"`
}
