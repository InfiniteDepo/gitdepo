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

// RestoreProjectRepoBundlesOption names the project to restore from its repositories' backup bundles
type RestoreProjectRepoBundlesOption struct {
	// the project; every repository with a bundle written while it was in it is restored, deleted ones too (the
	// project may be deleted)
	// required: true
	ProjectID int64 `json:"project_id" binding:"Required"`
	// restore each repository to its newest bundle written at or before this time; its newest bundle when not set
	// swagger:strfmt date-time
	At *time.Time `json:"at"`
	// the project deleted repositories are created in when their project is gone or not recorded in the bundle;
	// existing repositories are never moved
	TargetProjectID int64 `json:"target_project_id"`
	// replace the branches and tags of existing repositories that have some
	Force bool `json:"force"`
	// report what the restore would do, change nothing
	DryRun bool `json:"dry_run"`
}

// ProjectRepoBundleRestore is what a project restore did, or would do, with one repository
type ProjectRepoBundleRestore struct {
	RepoID int64 `json:"repo_id"`
	// the repository's full name when the chosen bundle was written
	RepoName string `json:"repo_name,omitempty"`
	// the bundle chosen, absent when the repository has none at that time
	BundleID int64 `json:"bundle_id,omitempty"`
	// swagger:strfmt date-time
	BundleCreated *time.Time `json:"bundle_created,omitempty"`
	// the project and the full name the branches and tags go to
	TargetProjectID int64  `json:"target_project_id,omitempty"`
	Target          string `json:"target,omitempty"`
	// "replace refs" (an existing repository), "create" (a deleted one, private) or "skip"
	Action string `json:"action"`
	// why the repository is skipped
	Reason string `json:"reason,omitempty"`
	// the repository a created one is
	NewRepoID int64 `json:"new_repo_id,omitempty"`
	// whether the restore applied the action
	Done bool `json:"done"`
	// a deleted repository the restore can't place as asked: a real run with one is refused whole
	RefusesRun bool `json:"refuses_run,omitempty"`
}

// ProjectRepoBundleRestoreReport is the result of a project restore from backup bundles
type ProjectRepoBundleRestoreReport struct {
	DryRun bool                        `json:"dry_run"`
	Repos  []*ProjectRepoBundleRestore `json:"repos"`
}
