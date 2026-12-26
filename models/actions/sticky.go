// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"
	"slices"

	"forgejo.org/models/db"

	"xorm.io/builder"
)

// StickyMode is stored in ActionRunJob.Sticky: the values can't change.
type StickyMode int

const (
	// StickyNone: the job goes to any matching runner.
	StickyNone StickyMode = iota
	// StickyFail: the job only goes to the run's sticky runner; when that runner is lost, the run fails.
	StickyFail
	// StickyFallback: as StickyFail, but when the runner is lost the jobs go to the next matching runner instead.
	StickyFallback
)

// stickyCond is the SQL form of StickyAllows, on action_run_job joined with action_run.
func stickyCond(runnerID int64) builder.Cond {
	return builder.Or(
		builder.Eq{"action_run_job.sticky": StickyNone},
		builder.Eq{"action_run.sticky_runner_id": 0},
		builder.Eq{"action_run.sticky_runner_id": runnerID},
	)
}

// StickyAllows tells if the runner may take job of run: a sticky job of a run that is pinned to a runner only goes to
// that runner.
func (job *ActionRunJob) StickyAllows(run *ActionRun, runnerID int64) bool {
	return job.Sticky == StickyNone || run.StickyRunnerID == 0 || run.StickyRunnerID == runnerID
}

// MayPin tells if a sticky job of run that runner takes pins the run to it: an ephemeral runner takes a single job,
// and a run is pinned once per attempt, so that a run whose runner was lost doesn't move from runner to runner.
func (run *ActionRun) MayPin(runner *ActionRunner) bool {
	return !runner.Ephemeral && !slices.Contains(run.PreExecutionWarningCodes, WarningCodeStickyRunnerReleased)
}

// ClaimStickyRun is how runner, taking a sticky job of run in the transaction that takes it, makes sure the run isn't
// held by another runner. When MayPin, it pins the run to the runner through the run's optimistic lock, so that a copy
// read before another runner pinned the run, or before the run was released, pins nothing and no copy read before the
// pin can undo it. Otherwise a conditional UPDATE checks that the run isn't pinned to another runner. ErrNoJobUpdated
// means the run changed since it was read; pinned tells if the run is now pinned to runner by this call.
func ClaimStickyRun(ctx context.Context, run *ActionRun, runner *ActionRunner) (pinned bool, err error) {
	if run.MayPin(runner) && run.StickyRunnerID != runner.ID {
		run.StickyRunnerID = runner.ID
		if err := UpdateRun(ctx, run, "sticky_runner_id"); errors.Is(err, ErrActionRunOutOfDate) {
			return false, ErrNoJobUpdated
		} else if err != nil {
			return false, err
		}
		return true, nil
	}
	res, err := db.GetEngine(ctx).Exec("UPDATE action_run SET sticky_runner_id = sticky_runner_id WHERE id = ? AND sticky_runner_id IN (0, ?)", run.ID, runner.ID)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return false, err
	} else if n != 1 {
		return false, ErrNoJobUpdated // another runner pinned the run since it was read
	}
	return false, nil
}
