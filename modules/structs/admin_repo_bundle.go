// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

import "time"

// RepoBundle is a backup bundle of a repository: a full one starts a chain, an incremental one holds the commits
// since the previous bundle of its chain
type RepoBundle struct {
	ID int64 `json:"id"`
	// the repository the bundle is of; it may be deleted
	RepoID int64 `json:"repo_id"`
	// the repository's full name when the bundle was written
	RepoName string `json:"repo_name"`
	// the full bundle of the chain, 0 for a full bundle
	FullID        int64  `json:"full_id"`
	DefaultBranch string `json:"default_branch"`
	// the branch and tag tips a restore to this bundle sets
	Refs map[string]string `json:"refs"`
	// size of the bundle file in bytes, 0 when only refs changed
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// swagger:strfmt date-time
	Created time.Time `json:"created"`
	// whether the local file is deleted (the local retention passed) while the off-cluster copy is kept
	LocalGone bool `json:"local_gone"`
	// when the file was copied off-cluster; absent if it wasn't (yet)
	// swagger:strfmt date-time
	OffClusterCopied *time.Time `json:"off_cluster_copied,omitempty"`
	// failed off-cluster copy attempts, and the reason of the last one (local, upload, checksum or retention), while
	// the copy isn't done; the details are in the server log
	OffClusterAttempts int    `json:"off_cluster_attempts"`
	OffClusterError    string `json:"off_cluster_error,omitempty"`
}

// RestoreRepoBundleOption names the point to restore and the repository to restore it into
type RestoreRepoBundleOption struct {
	// the repository the bundles are of (it may be deleted)
	// required: true
	SourceRepoID int64 `json:"source_repo_id" binding:"Required"`
	// restore to this bundle
	BundleID int64 `json:"bundle_id"`
	// restore to the newest bundle written at or before this time; the newest bundle when neither is set
	// swagger:strfmt date-time
	At *time.Time `json:"at"`
	// owner of the target repository
	// required: true
	Owner string `json:"owner" binding:"Required"`
	// name of the target repository, created (private) if missing
	// required: true
	Name string `json:"name" binding:"Required"`
	// replace the branches and tags of a target that has some
	Force bool `json:"force"`
}
