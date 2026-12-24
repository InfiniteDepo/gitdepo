// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"context"
	"time"
)

// RepoBundleRestoreParams are the parameters of a restore from backup bundles run by the server.
type RepoBundleRestoreParams struct {
	Doer         string
	SourceRepoID int64
	BundleID     int64
	At           int64 // unix time, 0 for the newest bundle
	Owner        string
	Name         string
	Force        bool
}

// RestoreRepoBundle asks the server to restore a repository from its backup bundles; it returns a summary.
func RestoreRepoBundle(ctx context.Context, params RepoBundleRestoreParams) (string, ResponseExtra) {
	req := newInternalRequest(ctx, "/api/internal/repo_bundle/restore", "POST", params)
	req.SetTimeout(3*time.Second, 0) // a restore takes long: no timeout
	resp, extra := requestJSONResp(req, &ResponseText{})
	if extra.HasError() {
		return "", extra
	}
	return resp.Text, extra
}
