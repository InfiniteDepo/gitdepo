// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"context"
	"time"
)

// ProjectSnapshotParams are the parameters of `gitdepo admin project-snapshot take|delete|restore`, run by the server.
type ProjectSnapshotParams struct {
	Action     string // take, delete or restore
	Doer       string
	ProjectID  int64 // take
	SnapshotID int64 // delete, restore
	NewProject string
	DryRun     bool // restore: check and report only
	Wikis      bool // restore: the wikis too
	// PauseWrites takes the snapshot with the writes of the project's repositories paused (take).
	PauseWrites bool
}

// ProjectSnapshot asks the server to take, delete or restore a project snapshot; it returns a summary.
func ProjectSnapshot(ctx context.Context, params ProjectSnapshotParams) (string, ResponseExtra) {
	req := newInternalRequest(ctx, "/api/internal/project_snapshot", "POST", params)
	req.SetTimeout(3*time.Second, 0) // a restore takes long: no timeout
	resp, extra := requestJSONResp(req, &ResponseText{})
	if extra.HasError() {
		return "", extra
	}
	return resp.Text, extra
}
