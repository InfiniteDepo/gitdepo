// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"context"
	"time"
)

// BackupRun asks the server to run a backup policy now and waits for the run; it returns a summary.
func BackupRun(ctx context.Context, policy string) (string, ResponseExtra) {
	req := newInternalRequest(ctx, "/api/internal/backup/run", "POST", map[string]string{"policy": policy})
	req.SetTimeout(3*time.Second, 0) // a run takes long: no timeout
	resp, extra := requestJSONResp(req, &ResponseText{})
	if extra.HasError() {
		return "", extra
	}
	return resp.Text, extra
}
