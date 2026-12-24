// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"context"
	"time"
)

// PullExportParams name the repository of a pull request export or import (owner/name or owner/project/name); an
// import also carries the document.
type PullExportParams struct {
	Repo     string
	Document []byte `json:",omitempty"` // the JSON document, as raw bytes
}

// SecretPurgeParams are the parameters of `admin secret-purge`.
type SecretPurgeParams struct {
	Repo    string
	Objects []string
	// Run purges; without it the server only reports
	Run              bool
	DropExportChains bool
}

// runRepoBackup posts params to the internal API and returns the JSON answer as text.
func runRepoBackup(ctx context.Context, path string, params any) (string, ResponseExtra) {
	req := newInternalRequest(ctx, path, "POST", params)
	req.SetTimeout(3*time.Second, 0) // these take long: no timeout
	resp, extra := requestJSONResp(req, &ResponseText{})
	if extra.HasError() {
		return "", extra
	}
	return resp.Text, extra
}

// PullExport returns the pull request document of a repository.
func PullExport(ctx context.Context, repo string) (string, ResponseExtra) {
	return runRepoBackup(ctx, "/api/internal/pulls/export", PullExportParams{Repo: repo})
}

// PullImport restores a pull request document into a repository and returns the report.
func PullImport(ctx context.Context, repo string, document []byte) (string, ResponseExtra) {
	return runRepoBackup(ctx, "/api/internal/pulls/import", PullExportParams{Repo: repo, Document: document})
}

// SecretPurge runs, or with DryRun only reports, the purge of objects from a repository and returns the report.
func SecretPurge(ctx context.Context, params SecretPurgeParams) (string, ResponseExtra) {
	return runRepoBackup(ctx, "/api/internal/secret_purge", params)
}
