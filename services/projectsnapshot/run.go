// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package projectsnapshot

import (
	"context"
	"fmt"

	audit_model "forgejo.org/models/audit"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	"forgejo.org/modules/process"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
)

// Start starts a restore (or a dry run) of a snapshot in the background, as the request's audit actor, and returns its
// run: the run's row holds its status and report as it goes. A second one of the same project is refused
// (ErrRestoreRunning) until the first ended.
func Start(ctx context.Context, doer *user_model.User, opts RestoreOptions) (*repo_model.ProjectRestoreRun, error) {
	if setting.GetMaintenance(ctx).ReadOnly() {
		return nil, ErrReadOnly
	}
	if repostorage.GetSnapshotter() == nil {
		return nil, ErrNoSnapshots
	}
	s, err := repo_model.GetProjectSnapshot(ctx, opts.SnapshotID)
	if err != nil {
		return nil, err
	}
	if opts.NewProject != "" {
		if err := repo_model.IsUsableGroupName(opts.NewProject); err != nil {
			return nil, err
		}
	}
	// the run outlives the request: it stops only with the server
	bg := audit_model.WithActor(graceful.GetManager().ShutdownContext(), audit_model.ActorFromContext(ctx))
	held, release, err := restoreLock(bg, s.GroupID)
	if err != nil {
		return nil, err
	}
	// a run still marked running is one an instance that stopped left: the lock is free
	if err := repo_model.FailInterruptedProjectRestoreRuns(held, s.GroupID); err != nil {
		release()
		return nil, err
	}
	run := &repo_model.ProjectRestoreRun{GroupID: s.GroupID, SnapshotID: s.ID, NewProject: opts.NewProject, DryRun: opts.DryRun, DoerID: doer.ID}
	if err := repo_model.InsertProjectRestoreRun(held, run); err != nil {
		release()
		return nil, err
	}
	what := "restore"
	if opts.DryRun {
		what = "dry run"
	}
	held, cancel, finished := process.GetManager().AddContext(held, fmt.Sprintf("Project %d: %s of snapshot %d", s.GroupID, what, s.ID))
	go func() {
		defer release()
		defer cancel()
		defer finished()
		save := func(status string, report *Report, runErr error) {
			copied := *run
			copied.Status = status
			if report != nil {
				b, err := json.Marshal(report)
				if err != nil {
					log.Error("Marshal the report of project restore run %d: %v", run.ID, err)
				}
				copied.Report = string(b)
			}
			if runErr != nil {
				copied.Error = util.StripControl(runErr.Error())
			}
			if err := repo_model.UpdateProjectRestoreRun(context.WithoutCancel(held), &copied); err != nil {
				log.Error("Update project restore run %d: %v", run.ID, err)
			}
		}
		var last *Report
		opts.Progress = func(r *Report) {
			last = r
			save(repo_model.ProjectRestoreRunning, r, nil)
		}
		report, err := restore(held, doer, s, opts)
		if report == nil {
			report = last
		}
		if err != nil {
			log.Error("Project restore run %d (snapshot %d): %v", run.ID, s.ID, err)
			save(repo_model.ProjectRestoreFailed, report, err)
			return
		}
		save(repo_model.ProjectRestoreDone, report, nil)
	}()
	return run, nil
}
