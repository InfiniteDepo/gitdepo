// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

import "time"

// ProjectSnapshot is a snapshot gitdepo took of a project's share
type ProjectSnapshot struct {
	ID int64 `json:"id"`
	// the project the snapshot is of; it may be deleted
	ProjectID int64  `json:"project_id"`
	Share     string `json:"share"`
	// the storage provider's name of the snapshot
	Snapshot string `json:"snapshot"`
	// swagger:strfmt date-time
	Created time.Time `json:"created"`
	// the repositories the snapshot holds
	Repos []*ProjectSnapshotRepo `json:"repos"`
	// the writes of its repositories were paused, so they are at one consistent point; else it is crash-consistent
	WritesPaused bool `json:"writes_paused"`
}

// ProjectSnapshotRepo is a repository a project snapshot holds
type ProjectSnapshotRepo struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// a secret purge cleaned the repository since: a restore never brings it back from this snapshot
	Purged bool `json:"purged"`
}

// RestoreProjectSnapshotOption chooses where a snapshot is restored
type RestoreProjectSnapshotOption struct {
	// restore into a new project of this name in the snapshot's organization; in place when empty
	NewProject string `json:"new_project"`
	// run every check and report what a restore would do, changing nothing
	DryRun bool `json:"dry_run"`
	// restore each repository's wiki too; off by default, since a secret purge doesn't cover wikis and the
	// snapshot's copy of a wiki may hold history removed since
	Wikis bool `json:"wikis"`
}

// ProjectRestoreRun is a restore (or dry run) of a project snapshot that runs in the background
type ProjectRestoreRun struct {
	ID         int64  `json:"id"`
	ProjectID  int64  `json:"project_id"`
	SnapshotID int64  `json:"snapshot_id"`
	NewProject string `json:"new_project,omitempty"`
	DryRun     bool   `json:"dry_run"`
	DoerID     int64  `json:"doer_id"`
	// running, done or failed
	Status string `json:"status"`
	// the error a failed run stopped with
	Error string `json:"error,omitempty"`
	// what the run did (or a dry run would do) with each repository, as far as it got
	Report *ProjectRestoreReport `json:"report,omitempty"`
	// swagger:strfmt date-time
	Created time.Time `json:"created"`
	// swagger:strfmt date-time
	Updated time.Time `json:"updated"`
}

// ProjectRestoreReport is what a project restore did with each repository of the snapshot
type ProjectRestoreReport struct {
	// the project restored into; 0 for a dry run into a new project
	ProjectID int64                    `json:"project_id"`
	DryRun    bool                     `json:"dry_run,omitempty"`
	Repos     []*ProjectRestoreOutcome `json:"repos"`
}

// ProjectRestoreOutcome is what a project restore did with one repository
type ProjectRestoreOutcome struct {
	// the repository in the snapshot; 0 for one added since
	RepoID int64  `json:"repo_id"`
	Name   string `json:"name"`
	// restored, recreated, skipped, partly restored or not restored (empty: not reached)
	Result string `json:"result"`
	// why it was skipped
	Reason string `json:"reason,omitempty"`
	// the repository a recreated one is now
	NewRepoID int64 `json:"new_repo_id,omitempty"`
	// the wiki was restored with it
	Wiki bool `json:"wiki,omitempty"`
	// pull request refs (refs/pull/<n>/head) restored for pull requests that still exist
	PullRefs int `json:"pull_refs,omitempty"`
	// pull requests (by number) from forks whose refs a restore into a new project leaves out
	ForkPullRefs []int64 `json:"fork_pull_refs,omitempty"`
}
