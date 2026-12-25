// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"errors"
	"net/http"

	backup_model "forgejo.org/models/backup"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	backup_service "forgejo.org/services/backup"
	"forgejo.org/services/context"
)

func toBackupPolicy(ctx *context.APIContext, p *backup_model.Policy) *api.BackupPolicy {
	opts, err := backup_service.Options(ctx, p)
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "Options", err)
		return nil
	}
	return &api.BackupPolicy{
		Name: opts.Name, Repos: opts.Repos, Orgs: opts.Orgs, Schedule: opts.Schedule, Profile: opts.Profile,
		Prefix: opts.Prefix, Tier: opts.Tier, KeepRuns: opts.KeepRuns, KeepDays: opts.KeepDays, Enabled: opts.Enabled,
		NextRun: p.NextRunUnix.AsTime(),
	}
}

func backupPolicyError(ctx *context.APIContext, err error) {
	switch {
	case errors.Is(err, backup_service.ErrRunning):
		ctx.Error(http.StatusConflict, "", err)
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusUnprocessableEntity, "", err)
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound(err)
	default:
		ctx.Error(http.StatusInternalServerError, "", err)
	}
}

// ListBackupPolicies lists the backup policies
func ListBackupPolicies(ctx *context.APIContext) {
	// swagger:operation GET /admin/backup/policies admin adminListBackupPolicies
	// ---
	// summary: List the backup policies
	// produces:
	// - application/json
	// responses:
	//   "200":
	//     "$ref": "#/responses/BackupPolicyList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	policies, err := backup_model.FindPolicies(ctx)
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "FindPolicies", err)
		return
	}
	res := make([]*api.BackupPolicy, 0, len(policies))
	for _, p := range policies {
		if res = append(res, toBackupPolicy(ctx, p)); ctx.Written() {
			return
		}
	}
	ctx.JSON(http.StatusOK, res)
}

// CreateBackupPolicy creates a backup policy
func CreateBackupPolicy(ctx *context.APIContext) {
	// swagger:operation POST /admin/backup/policies admin adminCreateBackupPolicy
	// ---
	// summary: Create a backup policy
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/CreateBackupPolicyOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/BackupPolicy"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "422":
	//     "$ref": "#/responses/validationError"
	form := web.GetForm(ctx).(*api.CreateBackupPolicyOption)
	keepRuns := backup_service.DefaultKeepRuns
	if form.KeepRuns != nil {
		keepRuns = *form.KeepRuns
	}
	p, err := backup_service.CreatePolicy(ctx, backup_service.PolicyOptions{
		Name: form.Name, Repos: form.Repos, Orgs: form.Orgs, Schedule: form.Schedule, Profile: form.Profile,
		Prefix: form.Prefix, Tier: form.Tier, KeepRuns: keepRuns, KeepDays: form.KeepDays,
		Enabled: form.Enabled == nil || *form.Enabled,
	})
	if err != nil {
		backupPolicyError(ctx, err)
		return
	}
	if res := toBackupPolicy(ctx, p); res != nil {
		ctx.JSON(http.StatusCreated, res)
	}
}

// EditBackupPolicy changes a backup policy
func EditBackupPolicy(ctx *context.APIContext) {
	// swagger:operation PATCH /admin/backup/policies/{name} admin adminEditBackupPolicy
	// ---
	// summary: Change a backup policy
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: name
	//   in: path
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditBackupPolicyOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/BackupPolicy"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	form := web.GetForm(ctx).(*api.EditBackupPolicyOption)
	p, err := backup_model.GetPolicyByName(ctx, ctx.Params(":name"))
	if err != nil {
		backupPolicyError(ctx, err)
		return
	}
	opts, err := backup_service.Options(ctx, p)
	if err != nil {
		backupPolicyError(ctx, err)
		return
	}
	set := func(dst, src *string) {
		if src != nil {
			*dst = *src
		}
	}
	set(&opts.Schedule, form.Schedule)
	set(&opts.Tier, form.Tier)
	opts.Repos, opts.Orgs = nil, nil // kept unless sent
	if form.Repos != nil {
		opts.Repos = *form.Repos
	}
	if form.Orgs != nil {
		opts.Orgs = *form.Orgs
	}
	if form.KeepRuns != nil {
		opts.KeepRuns = *form.KeepRuns
	}
	if form.KeepDays != nil {
		opts.KeepDays = *form.KeepDays
	}
	if form.Enabled != nil {
		opts.Enabled = *form.Enabled
	}
	if p, err = backup_service.UpdatePolicy(ctx, p.Name, opts); err != nil {
		backupPolicyError(ctx, err)
		return
	}
	if res := toBackupPolicy(ctx, p); res != nil {
		ctx.JSON(http.StatusOK, res)
	}
}

// DeleteBackupPolicy deletes a backup policy
func DeleteBackupPolicy(ctx *context.APIContext) {
	// swagger:operation DELETE /admin/backup/policies/{name} admin adminDeleteBackupPolicy
	// ---
	// summary: Delete a backup policy, its runs and the records of its objects; the objects in its target are kept
	// parameters:
	// - name: name
	//   in: path
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	if err := backup_service.DeletePolicy(ctx, ctx.Params(":name")); err != nil {
		backupPolicyError(ctx, err)
		return
	}
	ctx.Status(http.StatusNoContent)
}

// ListBackupRuns lists the runs of a backup policy
func ListBackupRuns(ctx *context.APIContext) {
	// swagger:operation GET /admin/backup/policies/{name}/runs admin adminListBackupRuns
	// ---
	// summary: List the runs of a backup policy, newest first
	// produces:
	// - application/json
	// parameters:
	// - name: name
	//   in: path
	//   type: string
	//   required: true
	// - name: limit
	//   in: query
	//   description: the most runs to list (default 50)
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/BackupRunList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	p, err := backup_model.GetPolicyByName(ctx, ctx.Params(":name"))
	if err != nil {
		backupPolicyError(ctx, err)
		return
	}
	limit := ctx.FormInt("limit")
	if limit <= 0 || limit > 1000 {
		limit = 50
	}
	runs, err := backup_model.FindRuns(ctx, p.ID, limit)
	if err != nil {
		backupPolicyError(ctx, err)
		return
	}
	res := make([]*api.BackupRun, len(runs))
	for i, r := range runs {
		res[i] = &api.BackupRun{
			ID: r.ID, Trigger: r.TriggeredBy, Status: r.Status, Started: r.StartedUnix.AsTime(), ReposOK: r.ReposOK,
			ReposFailed: r.ReposFailed, ObjectsSent: r.ObjectsSent, BytesUploaded: r.BytesUploaded, Catalog: r.Catalog,
			Errors: make([]api.BackupRunError, len(r.Errors)),
		}
		for j, e := range r.Errors {
			res[i].Errors[j] = api.BackupRunError{RepoID: e.RepoID, Reason: e.Reason}
		}
		if r.FinishedUnix != 0 {
			finished := r.FinishedUnix.AsTime()
			res[i].Finished = &finished
		}
	}
	ctx.JSON(http.StatusOK, res)
}

// StartBackupRun queues a run of a backup policy
func StartBackupRun(ctx *context.APIContext) {
	// swagger:operation POST /admin/backup/policies/{name}/runs admin adminStartBackupRun
	// ---
	// summary: Queue a run of a backup policy now; a run that finds the policy running is skipped
	// parameters:
	// - name: name
	//   in: path
	//   type: string
	//   required: true
	// responses:
	//   "202":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	p, err := backup_model.GetPolicyByName(ctx, ctx.Params(":name"))
	if err != nil {
		backupPolicyError(ctx, err)
		return
	}
	if err := backup_service.StartRun(p.ID); err != nil {
		backupPolicyError(ctx, err)
		return
	}
	ctx.Status(http.StatusAccepted)
}
