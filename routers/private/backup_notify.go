// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"errors"
	"fmt"
	"net/http"

	backup_model "forgejo.org/models/backup"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/private"
	"forgejo.org/modules/util"
	backup_notify "forgejo.org/services/backup/notify"
	app_context "forgejo.org/services/context"
)

// BackupNotifyTest sends a test notification for `gitdepo admin backup notify-test`.
func BackupNotifyTest(ctx *app_context.PrivateContext) {
	var ownerID int64
	if org := ctx.Req.FormValue("org"); org != "" {
		u, err := user_model.GetUserByName(ctx, org)
		if err != nil || !u.IsOrganization() {
			ctx.JSON(http.StatusNotFound, private.Response{UserMsg: "no such organization"})
			return
		}
		ownerID = u.ID
	}
	ch, err := backup_model.GetChannelByName(ctx, ownerID, ctx.Req.FormValue("channel"))
	if err == nil {
		var d *backup_model.Delivery
		if d, err = backup_notify.SendTest(ctx, ch.ID); err == nil {
			text := fmt.Sprintf("Test notification %d to %s: %s (%s", d.ID, ch.Name, d.Status, d.Class)
			if d.StatusCode != 0 {
				text += fmt.Sprintf(", %d", d.StatusCode)
			}
			ctx.JSON(http.StatusOK, private.ResponseText{Text: text + ")"})
			return
		}
	}
	status := http.StatusInternalServerError
	msg := "sending the test notification failed"
	if errors.Is(err, util.ErrNotExist) {
		status, msg = http.StatusNotFound, "no such channel"
	}
	ctx.JSON(status, private.Response{Err: err.Error(), UserMsg: msg})
}
