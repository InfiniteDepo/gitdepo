// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

import "time"

// UploadCodeScanningSarifOption uploads the results of a code scanning tool, as GitHub's API
// swagger:model
type UploadCodeScanningSarifOption struct {
	// the full commit ID the results are for
	// required: true
	CommitSHA string `json:"commit_sha" binding:"Required"`
	// refs/heads/<branch>, refs/tags/<tag> or refs/pull/<number>/head|merge
	// required: true
	Ref string `json:"ref" binding:"Required"`
	// the SARIF 2.1.0 file, gzip-compressed (at most 10 MiB) and then base64-encoded
	// required: true
	Sarif string `json:"sarif" binding:"Required"`
	// the directory the tool ran in, so that absolute file URIs become paths in the repository
	CheckoutURI string `json:"checkout_uri"`
	// when the analysis started (accepted for GitHub compatibility, not stored)
	StartedAt *time.Time `json:"started_at"`
	// accepted for GitHub compatibility; the tool name is read from the SARIF file
	ToolName string `json:"tool_name"`
}

// CodeScanningSarifsReceipt is the answer to a SARIF upload
// swagger:model
type CodeScanningSarifsReceipt struct {
	// the ID of the (first) analysis the upload made; an upload is processed before the answer is sent
	ID int64 `json:"id"`
	// the alerts of the uploaded ref
	URL string `json:"url"`
}

// CodeScanningAlertRule is the rule an alert was reported for
type CodeScanningAlertRule struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// the SARIF level: error, warning, note or none
	Severity string `json:"severity"`
	// critical, high, medium or low, from the rule's security-severity; null if it has none
	SecuritySeverityLevel *string `json:"security_severity_level"`
}

// CodeScanningAnalysisTool is the tool that reported an alert
type CodeScanningAnalysisTool struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// CodeScanningAlertLocation is a place in a file
type CodeScanningAlertLocation struct {
	Path        string `json:"path"`
	StartLine   int    `json:"start_line"`
	EndLine     int    `json:"end_line"`
	StartColumn int    `json:"start_column"`
	EndColumn   int    `json:"end_column"`
}

// CodeScanningAlertMessage is the text a tool gave for a result
type CodeScanningAlertMessage struct {
	Text string `json:"text"`
}

// CodeScanningAlertInstance is the place an alert was last reported at
type CodeScanningAlertInstance struct {
	Ref       string                    `json:"ref"`
	CommitSHA string                    `json:"commit_sha"`
	Message   CodeScanningAlertMessage  `json:"message"`
	Location  CodeScanningAlertLocation `json:"location"`
}

// CodeScanningAlert is a finding of a code scanning tool
// swagger:model
type CodeScanningAlert struct {
	Number    int64     `json:"number"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	URL       string    `json:"url"`
	HTMLURL   string    `json:"html_url"`
	// open, fixed or dismissed
	State string `json:"state"`
	// the commit of the first analysis that reported it
	FirstSeenCommitSHA string `json:"first_seen_commit_sha"`
	// the commit of the analysis that no longer reported it; null unless it was fixed
	FixedCommitSHA *string    `json:"fixed_commit_sha"`
	FixedAt        *time.Time `json:"fixed_at"`
	DismissedBy    *User      `json:"dismissed_by"`
	DismissedAt    *time.Time `json:"dismissed_at"`
	// "false positive", "won't fix" or "used in tests"
	DismissedReason    *string                   `json:"dismissed_reason"`
	DismissedComment   *string                   `json:"dismissed_comment"`
	Rule               CodeScanningAlertRule     `json:"rule"`
	Tool               CodeScanningAnalysisTool  `json:"tool"`
	MostRecentInstance CodeScanningAlertInstance `json:"most_recent_instance"`
}

// EditCodeScanningAlertOption dismisses or reopens a code scanning alert
// swagger:model
type EditCodeScanningAlertOption struct {
	// open (reopen a dismissed alert) or dismissed
	// required: true
	State string `json:"state" binding:"Required"`
	// required to dismiss: "false positive", "won't fix" or "used in tests"
	DismissedReason string `json:"dismissed_reason"`
	// at most 280 characters
	DismissedComment string `json:"dismissed_comment"`
}
