// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

import "time"

// BackupPolicy is a scheduled backup of repositories and organizations to a storage profile
type BackupPolicy struct {
	Name string `json:"name"`
	// repositories, as owner/name or owner/project/name
	Repos []string `json:"repos"`
	// organizations: every repository they have, now and later
	Orgs []string `json:"orgs"`
	// cron schedule, in the server's time zone unless it starts with CRON_TZ=
	Schedule string `json:"schedule"`
	// a [backup.profile.<name>] of app.ini
	Profile string `json:"profile"`
	Prefix  string `json:"prefix"`
	// storage tier of new bundles: Hot, Cool, Cold or Archive on Azure Blob, STANDARD, STANDARD_IA, GLACIER or DEEP_ARCHIVE on S3; empty for the storage's default
	Tier string `json:"tier"`
	// the newest keep_runs completed runs and the runs of the last keep_days days are kept (a failed run only by its age); the newest completed run always is
	KeepRuns int  `json:"keep_runs"`
	KeepDays int  `json:"keep_days"`
	Enabled  bool `json:"enabled"`
	// swagger:strfmt date-time
	NextRun time.Time `json:"next_run"`
}

// CreateBackupPolicyOption creates a backup policy
type CreateBackupPolicyOption struct {
	// required: true
	Name  string   `json:"name" binding:"Required"`
	Repos []string `json:"repos"`
	Orgs  []string `json:"orgs"`
	// required: true
	Schedule string `json:"schedule" binding:"Required"`
	// required: true
	Profile string `json:"profile" binding:"Required"`
	Prefix  string `json:"prefix"`
	Tier    string `json:"tier"`
	// the number of completed runs to keep
	// default: 30
	KeepRuns *int `json:"keep_runs"`
	KeepDays int  `json:"keep_days"`
	// default: true
	Enabled *bool `json:"enabled"`
}

// EditBackupPolicyOption changes a backup policy; its profile and prefix can't change
type EditBackupPolicyOption struct {
	Repos    *[]string `json:"repos"`
	Orgs     *[]string `json:"orgs"`
	Schedule *string   `json:"schedule"`
	Tier     *string   `json:"tier"`
	KeepRuns *int      `json:"keep_runs"`
	KeepDays *int      `json:"keep_days"`
	Enabled  *bool     `json:"enabled"`
}

// BackupRunError is a repository a backup run could not back up, or the reason the run failed
type BackupRunError struct {
	RepoID int64 `json:"repo_id,omitempty"`
	// bundle, no_bundle, source, upload or checksum for a repository; profile, catalog, disabled, interrupted or internal for the run
	Reason string `json:"reason"`
}

// BackupRun is one run of a backup policy
type BackupRun struct {
	ID int64 `json:"id"`
	// schedule or manual
	Trigger string `json:"trigger"`
	// running, succeeded, partial or failed
	Status string `json:"status"`
	// swagger:strfmt date-time
	Started time.Time `json:"started"`
	// swagger:strfmt date-time
	Finished      *time.Time       `json:"finished,omitempty"`
	ReposOK       int              `json:"repos_ok"`
	ReposFailed   int              `json:"repos_failed"`
	ObjectsSent   int              `json:"objects_uploaded"`
	BytesUploaded int64            `json:"bytes_uploaded"`
	Errors        []BackupRunError `json:"errors"`
	// key of the run's catalog below the policy's prefix
	Catalog string `json:"catalog,omitempty"`
}
