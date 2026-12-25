// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// ReleaseLostStickyRuns looks at the runs that are pinned to a runner and have sticky jobs waiting for it. When that
// runner can't take them any more (see stickyRunnerLost), the waiting sticky jobs fail, or, when they all have `fallback: any`, the run is unpinned so that the next
// matching runner takes them. Either way the run gets a warning that says so.
func ReleaseLostStickyRuns(ctx context.Context) error {
	var runIDs []int64
	if err := db.GetEngine(ctx).Table("action_run_job").Join("INNER", "action_run", "action_run.id = action_run_job.run_id").
		Where(builder.Neq{"action_run.sticky_runner_id": 0}).
		And(builder.Neq{"action_run_job.sticky": actions_model.StickyNone}).
		And(builder.Eq{"action_run_job.status": actions_model.StatusWaiting, "action_run_job.task_id": 0}).
		Distinct("action_run_job.run_id").Find(&runIDs); err != nil {
		return err
	}
	for _, runID := range runIDs {
		if err := releaseLostStickyRun(ctx, runID); err != nil {
			log.Error("sticky runner of run %d: %v", runID, err)
		}
	}
	return nil
}

func releaseLostStickyRun(ctx context.Context, runID int64) error {
	var failures []*jobFailure
	released := false
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		failures, released = failures[:0], false
		run, err := actions_model.GetRunByID(ctx, runID)
		if err != nil || run.StickyRunnerID == 0 {
			return err
		}
		var jobs []*actions_model.ActionRunJob
		if err := db.GetEngine(ctx).Where(builder.Eq{"run_id": runID, "status": actions_model.StatusWaiting, "task_id": 0}).
			And(builder.Neq{"sticky": actions_model.StickyNone}).Asc("id").Find(&jobs); err != nil {
			return err
		}
		lost, reason := stickyRunnerLost(ctx, run, jobs)
		if lost == nil {
			return nil
		}
		fail := false
		for _, job := range jobs {
			fail = fail || job.Sticky == actions_model.StickyFail
		}
		if !fail {
			run.StickyRunnerID = 0
			run.AddAttemptWarning(actions_model.WarningCodeStickyRunnerReleased, reason, string(lost.JobID))
			released = true
			if err := actions_model.UpdateRun(ctx, run, "sticky_runner_id", "pre_execution_warning_codes", "pre_execution_warning_details"); err != nil {
				return err
			}
			// the jobs are any matching runner's again: let the runners ask
			return actions_model.IncreaseTaskVersion(ctx, run.OwnerID, run.RepoID)
		}
		run.AddAttemptWarning(actions_model.WarningCodeStickyRunnerLost, reason, string(lost.JobID))
		if err := actions_model.UpdateRun(ctx, run, "pre_execution_warning_codes", "pre_execution_warning_details"); err != nil {
			return err
		}
		for _, job := range jobs {
			job.Status, job.Stopped = actions_model.StatusFailure, timeutil.TimeStampNow()
			n, err := actions_model.UpdateRunJobWithoutNotification(ctx, job,
				builder.Eq{"status": actions_model.StatusWaiting, "task_id": 0}, "status", "stopped")
			if err != nil {
				return err
			} else if n == 0 {
				continue // the runner took it meanwhile
			}
			if err := actions_model.CancelOpenDeployments(ctx, job.ID); err != nil {
				return err
			}
			failures = append(failures, &jobFailure{job, actions_model.StatusWaiting})
		}
		return nil
	}); err != nil {
		return err
	}
	if released {
		log.Info("run %d: its sticky runner is gone, its sticky jobs go to the next matching runner", runID)
	}
	notifyFailedJobs(ctx, failures)
	return nil
}

// Reasons why a run's sticky runner can't take its waiting sticky jobs, stored with the warning.
const (
	stickyLostDeleted = "deleted" // the runner was deleted
	stickyLostOffline = "offline" // offline for STICKY_RUNNER_LOST_AFTER
	stickyLostScope   = "scope"   // it no longer serves the run's repository (e.g. after a transfer)
	stickyLostLabels  = "labels"  // it lacks the labels of a waiting job
)

// stickyRunnerLost returns the first of the waiting sticky jobs of run that its sticky runner can't take, and why: the
// first job when the runner was deleted, has been offline for STICKY_RUNNER_LOST_AFTER (counted from the start of this
// process at the earliest, so that a restart doesn't count as offline) or no longer serves the run's repository by the
// dispatcher's rule. nil means the runner can still take them all.
func stickyRunnerLost(ctx context.Context, run *actions_model.ActionRun, jobs []*actions_model.ActionRunJob) (*actions_model.ActionRunJob, string) {
	if len(jobs) == 0 {
		return nil, ""
	}
	runner, err := actions_model.GetRunnerByID(ctx, run.StickyRunnerID)
	if errors.Is(err, util.ErrNotExist) {
		return jobs[0], stickyLostDeleted
	} else if err != nil {
		log.Error("sticky runner %d of run %d: %v", run.StickyRunnerID, run.ID, err)
		return nil, ""
	}
	seen := max(runner.LastOnline, timeutil.TimeStamp(setting.AppStartTime.Unix()))
	if seen < timeutil.TimeStampNow().AddDuration(-setting.Actions.StickyRunnerLostAfter) {
		return jobs[0], stickyLostOffline
	}
	if runner.RepoID != 0 && runner.RepoID != run.RepoID {
		return jobs[0], stickyLostScope
	} else if runner.RepoID == 0 && runner.OwnerID != 0 {
		var ownerID int64
		has, err := db.GetEngine(ctx).Table("repository").Where("id = ?", run.RepoID).Cols("owner_id").Get(&ownerID)
		if err != nil {
			log.Error("owner of the repository of run %d: %v", run.ID, err)
			return nil, ""
		} else if !has || ownerID != runner.OwnerID {
			return jobs[0], stickyLostScope
		}
	}
	for _, job := range jobs {
		if !job.ItRunsOn(runner.AgentLabels) {
			return job, stickyLostLabels
		}
	}
	return nil, ""
}
