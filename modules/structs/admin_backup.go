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

// BackupNotificationChannel is a place backup and restore events are sent to; header values and secrets are never
// returned, only their names
type BackupNotificationChannel struct {
	ID int64 `json:"id"`
	// the organization whose policies may use the channel, empty for an instance channel (and for an organization in
	// the trash, which org_id still names)
	Org string `json:"org"`
	// the organization's ID, 0 for an instance channel
	OrgID    int64  `json:"org_id"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	IsActive bool   `json:"is_active"`
	// email
	Addresses  []string `json:"addresses"`
	SiteAdmins bool     `json:"site_admins"`
	OrgOwners  bool     `json:"org_owners"`
	// http: of the URL only scheme and host are shown
	URL         string   `json:"url"`
	ContentType string   `json:"content_type"`
	HeaderNames []string `json:"header_names"`
	SecretNames []string `json:"secret_names"`
	Signed      bool     `json:"signed"`
	// the payload template as stored, in plain text; a token belongs in the channel's secrets, never here
	Template string `json:"template"`
	// swagger:strfmt date-time
	Created time.Time `json:"created_at"`
	// swagger:strfmt date-time
	Updated time.Time `json:"updated_at"`
}

// BackupNotificationValue is a header or named secret; an empty value keeps the stored value of that name
type BackupNotificationValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// CreateBackupNotificationChannelOption creates a notification channel
type CreateBackupNotificationChannelOption struct {
	// lower-case letters, digits and dashes, unique per owner
	// required: true
	Name string `json:"name" binding:"Required"`
	// email or http
	// required: true
	Type string `json:"type" binding:"Required"`
	// the organization whose policies may use the channel; empty for an instance channel
	Org        string   `json:"org"`
	IsActive   *bool    `json:"is_active"`
	Addresses  []string `json:"addresses"`
	SiteAdmins bool     `json:"site_admins"`
	// the owners of the channel's organization
	OrgOwners bool `json:"org_owners"`
	// an http(s) URL; its address must be allowed by ALLOWED_HOST_LIST in the [webhook] section
	URL string `json:"url"`
	// application/json if empty
	ContentType string `json:"content_type"`
	// sent with every request; the values are stored encrypted
	Headers []*BackupNotificationValue `json:"headers"`
	// named secrets for the payload template ({{.Secrets.name}}), stored encrypted
	Secrets []*BackupNotificationValue `json:"secrets"`
	// signs the body with HMAC-SHA256 in X-Hub-Signature-256, and X-Backup-Timestamp + "." + body in
	// X-Backup-Signature-256
	SigningSecret string `json:"signing_secret"`
	// a Go text/template over the event; the default JSON payload if empty. It is stored and shown as plain text:
	// never write a token into it, put it in secrets and use {{.Secrets.name}}. range only over .Failures (not
	// nested), no define, block or template, no variables but those of a range, no method with arguments, and only
	// the functions json, print, printf (without width or precision), println, and, or, not, eq, ne, lt, le, gt, ge,
	// len and index. For a JSON content type every text is JSON-escaped (put .Policy.Name in quotes, or write a
	// whole value with the json function) and the result must be valid JSON
	Template string `json:"template"`
}

// EditBackupNotificationChannelOption changes a notification channel; fields left out stay as they are. A new URL
// needs every header value, secret and the signing secret again.
type EditBackupNotificationChannelOption struct {
	Name       *string   `json:"name"`
	IsActive   *bool     `json:"is_active"`
	Addresses  *[]string `json:"addresses"`
	SiteAdmins *bool     `json:"site_admins"`
	OrgOwners  *bool     `json:"org_owners"`
	URL        *string   `json:"url"`
	// application/json if empty
	ContentType *string `json:"content_type"`
	// the complete list: a header left out is removed, one without a value keeps its stored value
	Headers *[]*BackupNotificationValue `json:"headers"`
	// the complete list: a secret left out is removed, one without a value keeps its stored value
	Secrets *[]*BackupNotificationValue `json:"secrets"`
	// empty removes the signing secret
	SigningSecret *string `json:"signing_secret"`
	// stored and shown as plain text: never write a token into it, put it in secrets and use {{.Secrets.name}}
	Template *string `json:"template"`
}

// BackupNotificationDelivery is one event sent to a channel; it holds no response body
type BackupNotificationDelivery struct {
	ID    int64  `json:"id"`
	Event string `json:"event"`
	// the run or restore job, 0 for a test
	RefID int64 `json:"ref_id"`
	// pending, sending, retrying, succeeded or failed
	Status string `json:"status"`
	// the HTTP status or SMTP reply code of the last try, 0 if none
	StatusCode int `json:"status_code"`
	// the class of the last try: ok, status 4xx, status 429, status 5xx, timeout, connection failed, host not allowed, smtp temporary, ...
	Class string `json:"class"`
	Tries int    `json:"tries"`
	// swagger:strfmt date-time
	Created time.Time `json:"created_at"`
	// swagger:strfmt date-time
	Updated time.Time `json:"updated_at"`
	// when a delivery that is retrying is tried again
	// swagger:strfmt date-time
	Next *time.Time `json:"next_try_at,omitempty"`
}
