// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	audit_model "forgejo.org/models/audit"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/modules/private"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/util"
	app_context "forgejo.org/services/context"
	"forgejo.org/services/projectsnapshot"
)

// ProjectSnapshot takes, deletes or restores a project snapshot for `gitdepo admin project-snapshot`, as the site
// admin named by the command.
func ProjectSnapshot(ctx *app_context.PrivateContext) {
	var params private.ProjectSnapshotParams
	if err := json.NewDecoder(ctx.Req.Body).Decode(&params); err != nil {
		ctx.JSON(http.StatusBadRequest, private.Response{UserMsg: "invalid request"})
		return
	}
	doer, err := user_model.GetUserByName(ctx, params.Doer)
	if err != nil || !user_model.IsUsableAdmin(ctx, doer.ID) {
		ctx.JSON(http.StatusForbidden, private.Response{UserMsg: "--doer must be a site administrator"})
		return
	}
	auditCtx := audit_model.WithActor(ctx, &audit_model.Actor{
		Type: audit_model.ActorCLI, Credential: audit_model.Credential{Type: audit_model.CredentialCLI},
		Task: fmt.Sprintf("project_snapshot_%s:%s(%d)", params.Action, doer.Name, doer.ID),
	})
	var text string
	switch params.Action {
	case "take":
		var group *repo_model.RepoGroup
		if group, err = repo_model.GetRepoGroupByIDAnyOwner(ctx, params.ProjectID); err == nil {
			var s *repo_model.ProjectSnapshot
			opts := projectsnapshot.TakeOptions{Reason: "manual"}
			if params.PauseWrites {
				opts.PauseWrites, opts.RequirePause = projectsnapshot.ManualWritePause(), true
			}
			if s, err = projectsnapshot.TakeWith(auditCtx, group, opts); err == nil {
				text = fmt.Sprintf("Took snapshot %d (%s) of project %d: %d repositories", s.ID, s.SnapshotID, group.ID, len(s.Repos))
				if s.WritesPaused {
					text += ", writes paused"
				}
			}
		}
	case "delete":
		var s *repo_model.ProjectSnapshot
		if s, err = repo_model.GetProjectSnapshot(ctx, params.SnapshotID); err == nil {
			if err = projectsnapshot.Delete(auditCtx, s, "manual"); err == nil {
				text = fmt.Sprintf("Deleted snapshot %d (%s of share %s)", s.ID, s.SnapshotID, s.Share)
			}
		}
	case "restore":
		var report *projectsnapshot.Report
		if report, err = projectsnapshot.Restore(auditCtx, doer, projectsnapshot.RestoreOptions{
			SnapshotID: params.SnapshotID, NewProject: params.NewProject, DryRun: params.DryRun, Wikis: params.Wikis,
		}); err == nil {
			head := fmt.Sprintf("Restored snapshot %d into project %d:", params.SnapshotID, report.GroupID)
			if params.DryRun {
				head = fmt.Sprintf("Dry run of snapshot %d, nothing changed; a restore would do:", params.SnapshotID)
			}
			lines := append([]string{head}, report.Lines()...)
			text = strings.Join(lines, "\n")
		}
	default:
		err = util.NewInvalidArgumentErrorf("unknown action %q", params.Action)
	}
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, util.ErrPermissionDenied):
			status = http.StatusForbidden
		case errors.Is(err, util.ErrNotExist):
			status = http.StatusNotFound
		case errors.Is(err, util.ErrInvalidArgument), errors.Is(err, util.ErrAlreadyExist), repostorage.IsErrShareNotReady(err):
			status = http.StatusBadRequest
		}
		msg := util.StripControl(err.Error())
		ctx.JSON(status, private.Response{Err: msg, UserMsg: msg})
		return
	}
	ctx.JSON(http.StatusOK, private.ResponseText{Text: text})
}
