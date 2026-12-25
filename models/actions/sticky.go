// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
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

// ClaimStickyRun is how a runner that takes a sticky job of a run checks, in the transaction that takes it, that the
// run isn't pinned to another runner: with pin, it pins the run to runnerID unless it is pinned to another runner,
// otherwise it only checks that the run isn't pinned. A conditional UPDATE, so that a runner that read the run before
// a pin committed can't take the job. False means another runner holds the run.
func ClaimStickyRun(ctx context.Context, runID, runnerID int64, pin bool) (bool, error) {
	var res interface{ RowsAffected() (int64, error) }
	var err error
	if pin {
		res, err = db.GetEngine(ctx).Exec("UPDATE action_run SET sticky_runner_id = ? WHERE id = ? AND sticky_runner_id IN (0, ?)", runnerID, runID, runnerID)
	} else {
		res, err = db.GetEngine(ctx).Exec("UPDATE action_run SET sticky_runner_id = 0 WHERE id = ? AND sticky_runner_id = 0", runID)
	}
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
