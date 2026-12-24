// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"errors"
	"fmt"
	"net/http"

	audit_model "forgejo.org/models/audit"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/modules/private"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	app_context "forgejo.org/services/context"
	"forgejo.org/services/repobundle"
)

// RestoreRepoBundle restores a repository from its backup bundles for `gitdepo admin repo-bundle restore`, as the
// site admin named by the command.
func RestoreRepoBundle(ctx *app_context.PrivateContext) {
	var params private.RepoBundleRestoreParams
	if err := json.NewDecoder(ctx.Req.Body).Decode(&params); err != nil {
		ctx.JSON(http.StatusBadRequest, private.Response{UserMsg: "invalid request"})
		return
	}
	doer, err := user_model.GetUserByName(ctx, params.Doer)
	if err != nil || !user_model.IsUsableAdmin(ctx, doer.ID) {
		ctx.JSON(http.StatusForbidden, private.Response{UserMsg: "--doer must be a site administrator"})
		return
	}
	// a command line run: its entries name the admin it runs as (data.task)
	auditCtx := audit_model.WithActor(ctx, &audit_model.Actor{
		Type: audit_model.ActorCLI, Credential: audit_model.Credential{Type: audit_model.CredentialCLI},
		Task: fmt.Sprintf("repo_bundle_restore:%s(%d)", doer.Name, doer.ID),
	})
	repo, b, err := repobundle.Restore(auditCtx, doer, repobundle.RestoreOptions{
		SourceRepoID: params.SourceRepoID, BundleID: params.BundleID, At: timeutil.TimeStamp(params.At),
		OwnerName: params.Owner, RepoName: params.Name, Force: params.Force,
	})
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, util.ErrPermissionDenied):
			status = http.StatusForbidden
		case errors.Is(err, util.ErrNotExist):
			status = http.StatusNotFound
		case errors.Is(err, util.ErrInvalidArgument), repobundle.IsErrCorrupt(err), repo_model.IsErrRepoAlreadyExist(err):
			status = http.StatusBadRequest
		}
		msg := util.StripControl(err.Error())
		ctx.JSON(status, private.Response{Err: msg, UserMsg: msg})
		return
	}
	ctx.JSON(http.StatusOK, private.ResponseText{
		Text: fmt.Sprintf("Restored %s to bundle %d of %s (%s)", repo.FullName(), b.ID, b.RepoName, b.CreatedUnix.AsTime().UTC().Format("2006-01-02 15:04:05Z")),
	})
}
