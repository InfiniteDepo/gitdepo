// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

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
	doer, auditCtx := restoreDoer(ctx, params.Doer, "repo_bundle_restore")
	if doer == nil {
		return
	}
	repo, b, err := repobundle.Restore(auditCtx, doer, repobundle.RestoreOptions{
		SourceRepoID: params.SourceRepoID, BundleID: params.BundleID, At: timeutil.TimeStamp(params.At),
		OwnerName: params.Owner, RepoName: params.Name, Force: params.Force,
	})
	if err != nil {
		restoreError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, private.ResponseText{
		Text: fmt.Sprintf("Restored %s to bundle %d of %s (%s)", repo.FullName(), b.ID, b.RepoName, b.CreatedUnix.AsTime().UTC().Format("2006-01-02 15:04:05Z")),
	})
}

// restoreDoer loads the site admin a command line restore runs as, and the audit context naming it (data.task); it
// answers the request and returns nil when the name isn't one.
func restoreDoer(ctx *app_context.PrivateContext, name, task string) (*user_model.User, context.Context) {
	doer, err := user_model.GetUserByName(ctx, name)
	if err != nil || !user_model.IsUsableAdmin(ctx, doer.ID) {
		ctx.JSON(http.StatusForbidden, private.Response{UserMsg: "--doer must be a site administrator"})
		return nil, nil
	}
	return doer, audit_model.WithActor(ctx, &audit_model.Actor{
		Type: audit_model.ActorCLI, Credential: audit_model.Credential{Type: audit_model.CredentialCLI},
		Task: fmt.Sprintf("%s:%s(%d)", task, doer.Name, doer.ID),
	})
}

func restoreError(ctx *app_context.PrivateContext, err error) {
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
}

// RestoreProjectRepoBundles restores a project's repositories from their backup bundles for `gitdepo admin
// repo-bundle restore-project`, as the site admin named by the command.
func RestoreProjectRepoBundles(ctx *app_context.PrivateContext) {
	var params private.RepoBundleProjectRestoreParams
	if err := json.NewDecoder(ctx.Req.Body).Decode(&params); err != nil {
		ctx.JSON(http.StatusBadRequest, private.Response{UserMsg: "invalid request"})
		return
	}
	doer, auditCtx := restoreDoer(ctx, params.Doer, "repo_bundle_restore_project")
	if doer == nil {
		return
	}
	report, err := repobundle.RestoreProject(auditCtx, doer, repobundle.ProjectRestoreOptions{
		GroupID: params.ProjectID, At: timeutil.TimeStamp(params.At), TargetGroupID: params.TargetProject,
		Force: params.Force, DryRun: params.DryRun,
	})
	if err != nil {
		restoreError(ctx, err)
		return
	}
	head := "Restored project %d:"
	if report.DryRun {
		head = "Dry run, nothing changed; a restore of project %d would:"
	}
	ctx.JSON(http.StatusOK, private.ResponseText{
		Text: fmt.Sprintf(head, params.ProjectID) + "\n" + strings.Join(report.Lines(), "\n"),
	})
}
