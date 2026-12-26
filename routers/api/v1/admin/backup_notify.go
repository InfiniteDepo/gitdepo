// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"errors"
	"net/http"

	backup_model "forgejo.org/models/backup"
	user_model "forgejo.org/models/user"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/routers/api/v1/utils"
	backup_notify "forgejo.org/services/backup/notify"
	"forgejo.org/services/context"
)

func toAPIBackupChannel(ctx *context.APIContext, v *backup_notify.View) *api.BackupNotificationChannel {
	c := &api.BackupNotificationChannel{
		ID: v.ID, Name: v.Name, Type: v.Type, IsActive: v.IsActive, Addresses: v.Config.Addresses,
		SiteAdmins: v.Config.SiteAdmins, OrgOwners: v.Config.OrgOwners, URL: v.URL, OrgID: v.OwnerID,
		ContentType: v.Config.ContentType, HeaderNames: v.HeaderNames, SecretNames: v.SecretNames, Signed: v.Signed,
		Template: v.Config.Template, Created: v.CreatedUnix.AsTime(), Updated: v.UpdatedUnix.AsTime(),
	}
	if c.Addresses == nil {
		c.Addresses = []string{}
	}
	if v.OwnerID != 0 {
		if org, err := user_model.GetUserByID(ctx, v.OwnerID); err == nil {
			c.Org = org.Name
		}
	}
	return c
}

func backupChannelError(ctx *context.APIContext, err error) {
	switch {
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound()
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusUnprocessableEntity, "", err)
	case errors.Is(err, util.ErrAlreadyExist):
		ctx.Error(http.StatusConflict, "", err)
	default:
		ctx.Error(http.StatusInternalServerError, "BackupNotificationChannel", err)
	}
}

func values(in []*api.BackupNotificationValue) *[]backup_notify.NameValue {
	out := make([]backup_notify.NameValue, 0, len(in))
	for _, v := range in {
		if v != nil {
			out = append(out, backup_notify.NameValue{Name: v.Name, Value: v.Value})
		}
	}
	return &out
}

func respondBackupChannel(ctx *context.APIContext, status int, id int64) {
	v, err := backup_notify.GetView(ctx, id)
	if err != nil {
		backupChannelError(ctx, err)
		return
	}
	ctx.JSON(status, toAPIBackupChannel(ctx, v))
}

// ListBackupNotificationChannels lists the backup notification channels
func ListBackupNotificationChannels(ctx *context.APIContext) {
	// swagger:operation GET /admin/backup/notification-channels admin adminListBackupNotificationChannels
	// ---
	// summary: List the backup notification channels
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     "$ref": "#/responses/BackupNotificationChannelList"
	//   "403":
	//     "$ref": "#/responses/forbidden"

	if !logShippingAdmin(ctx) {
		return
	}
	list, err := backup_notify.ListViews(ctx)
	if err != nil {
		backupChannelError(ctx, err)
		return
	}
	out := make([]*api.BackupNotificationChannel, 0, len(list))
	for _, v := range list {
		out = append(out, toAPIBackupChannel(ctx, v))
	}
	ctx.JSON(http.StatusOK, out)
}

// GetBackupNotificationChannel gets a backup notification channel
func GetBackupNotificationChannel(ctx *context.APIContext) {
	// swagger:operation GET /admin/backup/notification-channels/{id} admin adminGetBackupNotificationChannel
	// ---
	// summary: Get a backup notification channel
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the channel
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/BackupNotificationChannel"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"

	if !logShippingAdmin(ctx) {
		return
	}
	respondBackupChannel(ctx, http.StatusOK, ctx.ParamsInt64("id"))
}

// CreateBackupNotificationChannel creates a backup notification channel
func CreateBackupNotificationChannel(ctx *context.APIContext) {
	// swagger:operation POST /admin/backup/notification-channels admin adminCreateBackupNotificationChannel
	// ---
	// summary: Create a backup notification channel
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/CreateBackupNotificationChannelOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/BackupNotificationChannel"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "409":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"

	if !logShippingAdmin(ctx) {
		return
	}
	form := web.GetForm(ctx).(*api.CreateBackupNotificationChannelOption)
	in := backup_notify.Input{Type: form.Type, Name: &form.Name, IsActive: form.IsActive}
	if form.Org != "" {
		org, err := user_model.GetUserByName(ctx, form.Org)
		if err != nil || !org.IsOrganization() {
			ctx.Error(http.StatusUnprocessableEntity, "", "org: no such organization")
			return
		}
		in.OwnerID = org.ID
	}
	if form.Type == backup_model.ChannelEmail {
		in.Addresses, in.SiteAdmins, in.OrgOwners = &form.Addresses, &form.SiteAdmins, &form.OrgOwners
	} else {
		in.URL, in.ContentType, in.Template = &form.URL, &form.ContentType, &form.Template
		in.Headers, in.Secrets, in.SigningSecret = values(form.Headers), values(form.Secrets), &form.SigningSecret
	}
	c, err := backup_notify.Save(ctx, 0, in)
	if err != nil {
		backupChannelError(ctx, err)
		return
	}
	respondBackupChannel(ctx, http.StatusCreated, c.ID)
}

// EditBackupNotificationChannel changes a backup notification channel
func EditBackupNotificationChannel(ctx *context.APIContext) {
	// swagger:operation PATCH /admin/backup/notification-channels/{id} admin adminEditBackupNotificationChannel
	// ---
	// summary: Change a backup notification channel
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the channel
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditBackupNotificationChannelOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/BackupNotificationChannel"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/error"
	//   "422":
	//     "$ref": "#/responses/validationError"

	if !logShippingAdmin(ctx) {
		return
	}
	form := web.GetForm(ctx).(*api.EditBackupNotificationChannelOption)
	in := backup_notify.Input{
		Name: form.Name, IsActive: form.IsActive, Addresses: form.Addresses, SiteAdmins: form.SiteAdmins,
		OrgOwners: form.OrgOwners, URL: form.URL, ContentType: form.ContentType, SigningSecret: form.SigningSecret,
		Template: form.Template,
	}
	if form.Headers != nil {
		in.Headers = values(*form.Headers)
	}
	if form.Secrets != nil {
		in.Secrets = values(*form.Secrets)
	}
	id := ctx.ParamsInt64("id")
	if _, err := backup_notify.Save(ctx, id, in); err != nil {
		backupChannelError(ctx, err)
		return
	}
	respondBackupChannel(ctx, http.StatusOK, id)
}

// DeleteBackupNotificationChannel deletes a backup notification channel
func DeleteBackupNotificationChannel(ctx *context.APIContext) {
	// swagger:operation DELETE /admin/backup/notification-channels/{id} admin adminDeleteBackupNotificationChannel
	// ---
	// summary: Delete a backup notification channel and its delivery history
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the channel
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"

	if !logShippingAdmin(ctx) {
		return
	}
	if err := backup_notify.Delete(ctx, ctx.ParamsInt64("id")); err != nil {
		backupChannelError(ctx, err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

func toAPIBackupDelivery(d *backup_model.Delivery) *api.BackupNotificationDelivery {
	a := &api.BackupNotificationDelivery{
		ID: d.ID, Event: d.Event, RefID: d.RefID, Status: d.Status, StatusCode: d.StatusCode, Class: d.Class,
		Tries: d.Tries, Created: d.CreatedUnix.AsTime(), Updated: d.UpdatedUnix.AsTime(),
	}
	if d.Status == backup_model.DeliveryRetrying {
		t := d.NextUnix.AsTime()
		a.Next = &t
	}
	return a
}

// TestBackupNotificationChannel sends a test notification
func TestBackupNotificationChannel(ctx *context.APIContext) {
	// swagger:operation POST /admin/backup/notification-channels/{id}/test admin adminTestBackupNotificationChannel
	// ---
	// summary: Send a test notification to a backup notification channel
	// description: Sends a "test" event now, once, and returns its delivery (status code and class, never the response).
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the channel
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/BackupNotificationDelivery"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"

	if !logShippingAdmin(ctx) {
		return
	}
	d, err := backup_notify.SendTest(ctx, ctx.ParamsInt64("id"))
	if err != nil {
		backupChannelError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, toAPIBackupDelivery(d))
}

// ListBackupNotificationDeliveries lists the delivery history of a channel
func ListBackupNotificationDeliveries(ctx *context.APIContext) {
	// swagger:operation GET /admin/backup/notification-channels/{id}/deliveries admin adminListBackupNotificationDeliveries
	// ---
	// summary: List the deliveries of a backup notification channel, newest first
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the channel
	//   type: integer
	//   format: int64
	//   required: true
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/BackupNotificationDeliveryList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"

	if !logShippingAdmin(ctx) {
		return
	}
	ch, err := backup_model.GetChannel(ctx, ctx.ParamsInt64("id"))
	if err != nil {
		backupChannelError(ctx, err)
		return
	}
	opts := utils.GetListOptions(ctx)
	list, total, err := backup_model.FindDeliveries(ctx, ch.ID, opts)
	if err != nil {
		backupChannelError(ctx, err)
		return
	}
	out := make([]*api.BackupNotificationDelivery, 0, len(list))
	for _, d := range list {
		out = append(out, toAPIBackupDelivery(d))
	}
	ctx.SetLinkHeader(int(total), opts.PageSize)
	ctx.SetTotalCountHeader(total)
	ctx.JSON(http.StatusOK, out)
}
