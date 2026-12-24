// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"errors"
	"net/http"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/json"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/services/context"
	"forgejo.org/services/pullexport"
	"forgejo.org/services/secretpurge"
)

// backupRepo returns the repository of the request's {id}, or answers 404.
func backupRepo(ctx *context.APIContext) *repo_model.Repository {
	repo, err := repo_model.GetRepositoryByID(ctx, ctx.ParamsInt64(":id"))
	if err != nil {
		if repo_model.IsErrRepoNotExist(err) {
			ctx.NotFound()
		} else {
			ctx.Error(http.StatusInternalServerError, "GetRepositoryByID", err)
		}
		return nil
	}
	return repo
}

func backupError(ctx *context.APIContext, name string, err error) {
	switch {
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusUnprocessableEntity, name, err)
	case errors.Is(err, secretpurge.ErrBusy), errors.Is(err, secretpurge.ErrMoving), errors.As(err, new(repo_model.ErrSwitchingStorage)):
		ctx.Error(http.StatusConflict, name, err)
	default:
		ctx.Error(http.StatusInternalServerError, name, err)
	}
}

// ExportPulls exports the pull requests of a repository
func ExportPulls(ctx *context.APIContext) {
	// swagger:operation GET /admin/repos/{id}/pulls/export admin adminExportPulls
	// ---
	// summary: Export the pull requests of a repository, with their comments, reviews, tasks and head refs
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the repository
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/PullExportDocument"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	repo := backupRepo(ctx)
	if repo == nil {
		return
	}
	doc, err := pullexport.Export(ctx, repo)
	if err != nil {
		backupError(ctx, "Export", err)
		return
	}
	ctx.JSON(http.StatusOK, doc)
}

// ImportPulls restores exported pull requests into a repository
func ImportPulls(ctx *context.APIContext) {
	// swagger:operation POST /admin/repos/{id}/pulls/import admin adminImportPulls
	// ---
	// summary: Restore the pull requests of an export into a restored repository, with their numbers
	// description: Numbers the repository already uses are skipped. Users are matched by ID and name, then by name;
	//   the others become the ghost user, with their name kept as the original author.
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the repository
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   description: the document GET /admin/repos/{id}/pulls/export returned
	//   required: true
	//   schema:
	//     type: object
	// responses:
	//   "200":
	//     "$ref": "#/responses/PullImportReport"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"
	repo := backupRepo(ctx)
	if repo == nil {
		return
	}
	doc := new(pullexport.Document)
	if err := json.NewDecoder(ctx.Req.Body).Decode(doc); err != nil {
		ctx.Error(http.StatusUnprocessableEntity, "Decode", err)
		return
	}
	report, err := pullexport.Import(ctx, repo, doc)
	if err != nil {
		backupError(ctx, "Import", err)
		return
	}
	ctx.JSON(http.StatusOK, report)
}

// PurgeObjects removes rewritten objects from a repository
func PurgeObjects(ctx *context.APIContext) {
	// swagger:operation POST /admin/repos/{id}/secret-purge admin adminPurgeObjects
	// ---
	// summary: Remove objects rewritten out of a repository's history from its reflogs, trial-merge refs and packs
	// description: Only reports what it would do unless dry_run is false. The report lists the refs that still reach
	//   each object, the snapshots and export chains that may hold them, and whether every object is gone.
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the repository
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   required: true
	//   schema:
	//     "$ref": "#/definitions/SecretPurgeOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/SecretPurgeReport"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"
	repo := backupRepo(ctx)
	if repo == nil {
		return
	}
	form := web.GetForm(ctx).(*api.SecretPurgeOption)
	report, err := secretpurge.Purge(ctx, repo, secretpurge.Options{
		Objects: form.Objects, DryRun: form.DryRun == nil || *form.DryRun, DropExportChains: form.DropExportChains,
	})
	if err != nil {
		backupError(ctx, "Purge", err)
		return
	}
	ctx.JSON(http.StatusOK, report)
}
