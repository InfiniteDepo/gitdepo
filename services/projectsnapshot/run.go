// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package projectsnapshot

import (
	"context"
	"errors"
	"fmt"
	"time"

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

// progressInterval is how often a background run saves its report as it grows.
var progressInterval = 3 * time.Second

// finalSaveTries is how often a background run tries to store how it ended.
const finalSaveTries = 3

// RunStarted, when set, is called by a background run once it holds the project's restore lock (tests hold a run
// there).
var RunStarted func()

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
	} else if _, err := repo_model.GetRepoGroupByID(ctx, s.OwnerID, s.GroupID); errors.Is(err, repo_model.ErrRepoGroupNotExist) {
		return nil, util.NewInvalidArgumentErrorf("the snapshot's project is gone: restore it into a new project")
	} else if err != nil {
		return nil, err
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
		// the row outlives the run's context: a cancelled run still records how it ended
		saveCtx := context.WithoutCancel(held)
		save := func(status string, report *Report, runErr error) error {
			copied := *run
			copied.Status = status
			if report != nil {
				b, err := json.Marshal(report)
				if err != nil {
					return err
				}
				copied.Report = string(b)
			}
			if runErr != nil {
				copied.Error = util.StripControl(runErr.Error())
			}
			return repo_model.UpdateProjectRestoreRun(saveCtx, &copied)
		}
		// progress is saved at most every progressInterval (the report grows with each repository, so saving it
		// after every one would write O(n²)); the final save writes it whole
		var last *Report
		var saved time.Time
		opts.Progress = func(r *Report) {
			last = r
			if time.Since(saved) < progressInterval {
				return
			}
			saved = time.Now()
			if err := save(repo_model.ProjectRestoreRunning, r, nil); err != nil {
				log.Error("Update project restore run %d: %v", run.ID, err)
			}
		}
		if RunStarted != nil {
			RunStarted()
		}
		report, err := restore(held, doer, s, opts)
		if report == nil {
			report = last
		}
		status := repo_model.ProjectRestoreDone
		if err != nil {
			log.Error("Project restore run %d (snapshot %d): %v", run.ID, s.ID, err)
			status = repo_model.ProjectRestoreFailed
		}
		var saveErr error
		for try := range finalSaveTries {
			if saveErr = save(status, report, err); saveErr == nil {
				return
			}
			log.Error("Update project restore run %d (try %d): %v", run.ID, try+1, saveErr)
			time.Sleep(time.Duration(try+1) * time.Second)
		}
		// the report can't be stored: at least the run must not stay "running"
		if err := repo_model.FailProjectRestoreRun(saveCtx, run.ID, "the run's report could not be stored"); err != nil {
			log.Error("Mark project restore run %d failed: %v", run.ID, err)
		}
	}()
	return run, nil
}
