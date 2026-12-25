// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	audit_model "forgejo.org/models/audit"
	backup_model "forgejo.org/models/backup"
	"forgejo.org/modules/json"
	"forgejo.org/modules/private"
	"forgejo.org/modules/util"
	backup_service "forgejo.org/services/backup"
	app_context "forgejo.org/services/context"
)

// BackupRun runs a backup policy for `gitdepo admin backup run` and answers when the run ended.
func BackupRun(ctx *app_context.PrivateContext) {
	var params struct{ Policy string }
	if err := json.NewDecoder(ctx.Req.Body).Decode(&params); err != nil {
		ctx.JSON(http.StatusBadRequest, private.Response{UserMsg: "invalid request"})
		return
	}
	p, err := backup_model.GetPolicyByName(ctx, params.Policy)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, util.ErrNotExist) {
			status = http.StatusNotFound
		}
		ctx.JSON(status, private.Response{Err: err.Error(), UserMsg: err.Error()})
		return
	}
	run, err := backup_service.Run(audit_model.WithCLI(ctx), p.ID, backup_service.TriggerManual)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, backup_service.ErrRunning) {
			status = http.StatusConflict
		}
		ctx.JSON(status, private.Response{Err: err.Error(), UserMsg: err.Error()})
		return
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Run %d of %s: %s, %d repositories backed up, %d failed, %d objects and %d bytes uploaded",
		run.ID, p.Name, run.Status, run.ReposOK, run.ReposFailed, run.ObjectsSent, run.BytesUploaded)
	for _, e := range run.Errors {
		if e.RepoID != 0 {
			fmt.Fprintf(&text, "\nrepository %d: %s", e.RepoID, e.Reason)
		} else {
			text.WriteString("\nrun: " + e.Reason)
		}
	}
	ctx.JSON(http.StatusOK, private.ResponseText{Text: text.String()})
}
