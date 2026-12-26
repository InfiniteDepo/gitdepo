// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"context"
	"net/url"
)

// BackupNotifyTest asks the server to send a test notification to the channel named name (of the organization org,
// "" for an instance channel); it returns the outcome.
func BackupNotifyTest(ctx context.Context, org, name string) (string, ResponseExtra) {
	reqURL := "/api/internal/backup/notify_test?channel=" + url.QueryEscape(name) + "&org=" + url.QueryEscape(org)
	req := newInternalRequest(ctx, reqURL, "POST")
	resp, extra := requestJSONResp(req, &ResponseText{})
	if extra.HasError() {
		return "", extra
	}
	return resp.Text, extra
}
