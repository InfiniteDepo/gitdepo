// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"errors"
	"net/http"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	"forgejo.org/modules/repostorage"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/services/context"
	"forgejo.org/services/projectsnapshot"
)

// maxListedRestoreRuns bounds the runs a project's list shows, newest first.
const maxListedRestoreRuns = 50

func toProjectSnapshot(s *repo_model.ProjectSnapshot) *api.ProjectSnapshot {
	res := &api.ProjectSnapshot{ID: s.ID, ProjectID: s.GroupID, Share: s.Share, Snapshot: s.SnapshotID, Created: s.CreatedUnix.AsTime(), WritesPaused: s.WritesPaused}
	for _, r := range s.Repos {
		res.Repos = append(res.Repos, &api.ProjectSnapshotRepo{ID: r.ID, Name: r.Name, Purged: s.IsPurged(r.ID)})
	}
	return res
}

func toProjectRestoreRun(r *repo_model.ProjectRestoreRun) *api.ProjectRestoreRun {
	res := &api.ProjectRestoreRun{
		ID: r.ID, ProjectID: r.GroupID, SnapshotID: r.SnapshotID, NewProject: r.NewProject, DryRun: r.DryRun, DoerID: r.DoerID,
		Status: r.Status, Error: r.Error, Created: r.CreatedUnix.AsTime(), Updated: r.UpdatedUnix.AsTime(),
	}
	if r.Report != "" {
		res.Report = new(api.ProjectRestoreReport)
		if err := json.Unmarshal([]byte(r.Report), res.Report); err != nil {
			log.Error("Report of project restore run %d: %v", r.ID, err)
			res.Report = nil
		}
	}
	return res
}

// projectSnapshotError answers an error of the snapshot service.
func projectSnapshotError(ctx *context.APIContext, name string, err error) {
	switch {
	case errors.Is(err, projectsnapshot.ErrReadOnly):
		ctx.Error(http.StatusServiceUnavailable, "", err)
	case errors.Is(err, projectsnapshot.ErrRestoreRunning), errors.Is(err, util.ErrAlreadyExist):
		ctx.Error(http.StatusConflict, "", err)
	case errors.Is(err, util.ErrPermissionDenied):
		ctx.Error(http.StatusForbidden, "", err)
	case errors.Is(err, util.ErrNotExist), errors.Is(err, repo_model.ErrRepoGroupNotExist):
		ctx.NotFound(err)
	case errors.Is(err, util.ErrInvalidArgument), repostorage.IsErrShareNotReady(err):
		ctx.Error(http.StatusUnprocessableEntity, "", err)
	default:
		ctx.Error(http.StatusInternalServerError, name, err)
	}
}

// ListProjectSnapshots lists the snapshots of a project
func ListProjectSnapshots(ctx *context.APIContext) {
	// swagger:operation GET /admin/projects/{id}/snapshots admin adminListProjectSnapshots
	// ---
	// summary: List the snapshots of a project, newest first
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the project; it may be deleted
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/ProjectSnapshotList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	snapshots, err := repo_model.FindProjectSnapshots(ctx, ctx.ParamsInt64(":id"))
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "FindProjectSnapshots", err)
		return
	}
	res := make([]*api.ProjectSnapshot, len(snapshots))
	for i, s := range snapshots {
		res[i] = toProjectSnapshot(s)
	}
	ctx.JSON(http.StatusOK, res)
}

// TakeProjectSnapshot takes a snapshot of a project now
func TakeProjectSnapshot(ctx *context.APIContext) {
	// swagger:operation POST /admin/projects/{id}/snapshots admin adminTakeProjectSnapshot
	// ---
	// summary: Take a snapshot of a project's share now
	// description: Only a storage provider that takes snapshots (Azure Files) has them; another one answers 422.
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the project
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "201":
	//     "$ref": "#/responses/ProjectSnapshot"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "503":
	//     description: the instance is in read-only maintenance mode
	group, err := repo_model.GetRepoGroupByIDAnyOwner(ctx, ctx.ParamsInt64(":id"))
	if err != nil {
		projectSnapshotError(ctx, "GetRepoGroupByIDAnyOwner", err)
		return
	}
	s, err := projectsnapshot.Take(ctx, group, "manual")
	if err != nil {
		projectSnapshotError(ctx, "Take", err)
		return
	}
	ctx.JSON(http.StatusCreated, toProjectSnapshot(s))
}

// RestoreProjectSnapshot starts a restore of a project snapshot
func RestoreProjectSnapshot(ctx *context.APIContext) {
	// swagger:operation POST /admin/projects/{id}/snapshots/{snapshot}/restore admin adminRestoreProjectSnapshot
	// ---
	// summary: Start a restore (or a dry run) of a project snapshot in the background
	// description: Restores the project's repositories (with their wikis when asked for) and the refs of pull requests that still exist, in place or into a new project; an in-place restore of a deleted project is refused (422). Every repository is checked first; a dry run reports what a restore would do and changes nothing. One restore of a project runs at a time (409). Follow the run with GET /admin/projects/{id}/restores/{run}.
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the snapshot's project; it may be deleted
	//   type: integer
	//   format: int64
	//   required: true
	// - name: snapshot
	//   in: path
	//   description: id of the snapshot
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/RestoreProjectSnapshotOption"
	// responses:
	//   "202":
	//     "$ref": "#/responses/ProjectRestoreRun"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "503":
	//     description: the instance is in read-only maintenance mode
	form := web.GetForm(ctx).(*api.RestoreProjectSnapshotOption)
	s, err := repo_model.GetProjectSnapshot(ctx, ctx.ParamsInt64(":snapshot"))
	if err != nil || s.GroupID != ctx.ParamsInt64(":id") {
		ctx.NotFound()
		return
	}
	run, err := projectsnapshot.Start(ctx, ctx.Doer(), projectsnapshot.RestoreOptions{
		SnapshotID: s.ID, NewProject: form.NewProject, DryRun: form.DryRun, Wikis: form.Wikis,
	})
	if err != nil {
		projectSnapshotError(ctx, "Start", err)
		return
	}
	ctx.JSON(http.StatusAccepted, toProjectRestoreRun(run))
}

// ListProjectRestoreRuns lists the restore runs of a project
func ListProjectRestoreRuns(ctx *context.APIContext) {
	// swagger:operation GET /admin/projects/{id}/restores admin adminListProjectRestoreRuns
	// ---
	// summary: List the latest restores (and dry runs) of a project's snapshots, newest first
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the snapshot's project; it may be deleted
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/ProjectRestoreRunList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	runs, err := repo_model.FindProjectRestoreRuns(ctx, ctx.ParamsInt64(":id"), maxListedRestoreRuns)
	if err != nil {
		ctx.Error(http.StatusInternalServerError, "FindProjectRestoreRuns", err)
		return
	}
	res := make([]*api.ProjectRestoreRun, len(runs))
	for i, r := range runs {
		res[i] = toProjectRestoreRun(r)
	}
	ctx.JSON(http.StatusOK, res)
}

// GetProjectRestoreRun returns a restore run of a project
func GetProjectRestoreRun(ctx *context.APIContext) {
	// swagger:operation GET /admin/projects/{id}/restores/{run} admin adminGetProjectRestoreRun
	// ---
	// summary: Get a restore (or dry run) of a project's snapshot, with its progress and report
	// produces:
	// - application/json
	// parameters:
	// - name: id
	//   in: path
	//   description: id of the snapshot's project; it may be deleted
	//   type: integer
	//   format: int64
	//   required: true
	// - name: run
	//   in: path
	//   description: id of the run
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/ProjectRestoreRun"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	run, err := repo_model.GetProjectRestoreRun(ctx, ctx.ParamsInt64(":id"), ctx.ParamsInt64(":run"))
	if err != nil {
		projectSnapshotError(ctx, "GetProjectRestoreRun", err)
		return
	}
	ctx.JSON(http.StatusOK, toProjectRestoreRun(run))
}
