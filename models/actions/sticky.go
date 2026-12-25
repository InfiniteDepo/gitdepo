// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import "xorm.io/builder"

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
