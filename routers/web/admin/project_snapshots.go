// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"errors"
	"fmt"
	"html"
	"net/http"

	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/base"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	"forgejo.org/services/context"
	"forgejo.org/services/projectsnapshot"
)

const (
	tplProjectSnapshots    base.TplName = "admin/project_snapshots"
	tplProjectSnapshotRuns base.TplName = "admin/project_snapshot_runs"
)

// maxListedSnapshotRuns bounds the restore runs a project's page lists, newest first.
const maxListedSnapshotRuns = 20

// snapshotRun is a restore run with its report, for the page.
type snapshotRun struct {
	*repo_model.ProjectRestoreRun
	Report *projectsnapshot.Report
}

// ProjectSnapshots lists the projects that have snapshots, or with ?project= (or /{project}) one project's snapshots
// and restores.
func ProjectSnapshots(ctx *context.Context) {
	ctx.Data["Title"] = ctx.Tr("admin.project_snapshots")
	ctx.Data["PageIsAdminProjectSnapshots"] = true
	ctx.Data["CanSnapshot"] = repostorage.GetSnapshotter() != nil
	projectID := ctx.ParamsInt64(":project")
	if projectID == 0 {
		if projectID = ctx.FormInt64("project"); projectID != 0 {
			ctx.Redirect(fmt.Sprintf("%s/admin/storage/snapshots/%d", setting.AppSubURL, projectID))
			return
		}
		projects, err := repo_model.CountProjectSnapshotsByProject(ctx)
		if err != nil {
			ctx.ServerError("CountProjectSnapshotsByProject", err)
			return
		}
		ctx.Data["Projects"] = projects
		ctx.HTML(http.StatusOK, tplProjectSnapshots)
		return
	}
	ctx.Data["ProjectID"] = projectID
	ctx.Data["Link"] = fmt.Sprintf("%s/admin/storage/snapshots/%d", setting.AppSubURL, projectID)
	if !loadSnapshotRuns(ctx, projectID) {
		return
	}
	if ctx.FormBool("runs_only") {
		ctx.HTML(http.StatusOK, tplProjectSnapshotRuns)
		return
	}
	// a deleted project is restored into a new one only
	if group, err := repo_model.GetRepoGroupByIDAnyOwner(ctx, projectID); err == nil {
		owner, err := user_model.GetUserByID(ctx, group.OwnerID)
		if err != nil {
			ctx.ServerError("GetUserByID", err)
			return
		}
		ctx.Data["Project"], ctx.Data["ProjectLink"] = owner.Name+"/"+group.Name, group.Link(owner.Name)
	} else if !errors.Is(err, repo_model.ErrRepoGroupNotExist) {
		ctx.ServerError("GetRepoGroupByIDAnyOwner", err)
		return
	}
	snapshots, err := repo_model.FindProjectSnapshots(ctx, projectID)
	if err != nil {
		ctx.ServerError("FindProjectSnapshots", err)
		return
	}
	ctx.Data["Snapshots"] = snapshots
	ctx.HTML(http.StatusOK, tplProjectSnapshots)
}

// loadSnapshotRuns puts the project's latest restore runs on the page.
func loadSnapshotRuns(ctx *context.Context, projectID int64) bool {
	runs, err := repo_model.FindProjectRestoreRuns(ctx, projectID, maxListedSnapshotRuns)
	if err != nil {
		ctx.ServerError("FindProjectRestoreRuns", err)
		return false
	}
	views := make([]*snapshotRun, len(runs))
	for i, r := range runs {
		views[i] = &snapshotRun{ProjectRestoreRun: r}
		if r.Report != "" {
			views[i].Report = new(projectsnapshot.Report)
			if err := json.Unmarshal([]byte(r.Report), views[i].Report); err != nil {
				log.Error("Report of project restore run %d: %v", r.ID, err)
				views[i].Report = nil
			}
		}
		if r.Status == repo_model.ProjectRestoreRunning {
			ctx.Data["RunActive"] = true
		}
	}
	ctx.Data["Runs"] = views
	return true
}

// snapshotFlash shows an error of the snapshot service, or answers with an error page for an unexpected one.
func snapshotFlash(ctx *context.Context, name string, err error) bool {
	if errors.Is(err, util.ErrInvalidArgument) || errors.Is(err, util.ErrAlreadyExist) || errors.Is(err, util.ErrNotExist) ||
		errors.Is(err, util.ErrPermissionDenied) || errors.Is(err, repo_model.ErrRepoGroupNotExist) {
		ctx.Flash.Error(html.EscapeString(err.Error())) // Flash.Error renders HTML
		return true
	}
	ctx.ServerError(name, err)
	return false
}

// TakeProjectSnapshot takes a snapshot of the project now.
func TakeProjectSnapshot(ctx *context.Context) {
	projectID := ctx.ParamsInt64(":project")
	link := fmt.Sprintf("%s/admin/storage/snapshots/%d", setting.AppSubURL, projectID)
	group, err := repo_model.GetRepoGroupByIDAnyOwner(ctx, projectID)
	if errors.Is(err, repo_model.ErrRepoGroupNotExist) {
		ctx.NotFound("GetRepoGroupByIDAnyOwner", err)
		return
	} else if err != nil {
		ctx.ServerError("GetRepoGroupByIDAnyOwner", err)
		return
	}
	s, err := projectsnapshot.Take(ctx, group, "manual")
	if err != nil {
		if snapshotFlash(ctx, "Take", err) {
			ctx.Redirect(link)
		}
		return
	}
	ctx.Flash.Success(ctx.Tr("admin.project_snapshots.taken", s.ID))
	ctx.Redirect(link)
}

// RestoreProjectSnapshot starts a restore (or a dry run) of one of the project's snapshots in the background.
func RestoreProjectSnapshot(ctx *context.Context) {
	projectID := ctx.ParamsInt64(":project")
	link := fmt.Sprintf("%s/admin/storage/snapshots/%d", setting.AppSubURL, projectID)
	s, err := repo_model.GetProjectSnapshot(ctx, ctx.FormInt64("snapshot_id"))
	if err != nil || s.GroupID != projectID {
		ctx.NotFound("GetProjectSnapshot", err)
		return
	}
	dryRun := ctx.FormBool("dry_run")
	if _, err := projectsnapshot.Start(ctx, ctx.Doer, projectsnapshot.RestoreOptions{
		SnapshotID: s.ID, NewProject: ctx.FormTrim("new_project"), DryRun: dryRun, Wikis: ctx.FormBool("wikis"),
	}); err != nil {
		if errors.Is(err, projectsnapshot.ErrRestoreRunning) {
			ctx.Flash.Error(ctx.Tr("admin.project_snapshots.running"))
		} else if !snapshotFlash(ctx, "Start", err) {
			return
		}
		ctx.Redirect(link)
		return
	}
	if dryRun {
		ctx.Flash.Success(ctx.Tr("admin.project_snapshots.preview_started"))
	} else {
		ctx.Flash.Success(ctx.Tr("admin.project_snapshots.restore_started"))
	}
	ctx.Redirect(link)
}
