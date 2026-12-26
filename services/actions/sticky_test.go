// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"testing"
	"time"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	"forgejo.org/models/unittest"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	stickyRunID   = 34951
	stickyBuild   = 47351 // sticky
	stickyTest    = 47352 // sticky
	stickyLint    = 47353 // not sticky
	stickyRunnerA = 41651
	stickyRunnerB = 41652
	stickyPod     = 41653 // ephemeral
)

func prepareSticky(t *testing.T) {
	t.Helper()
	t.Cleanup(unittest.OverrideFixtures("services/actions/TestStickyRunners"))
	require.NoError(t, unittest.PrepareTestDatabase())
	// the emitter runs after a job fails; nothing waits on it here
	cfg, err := setting.NewConfigProviderFromData("[queue.actions_ready_job]\nTYPE = immediate\n")
	require.NoError(t, err)
	t.Cleanup(test.MockVariableValue(&setting.CfgProvider, cfg))
	q := queue.CreateUniqueQueue(t.Context(), "actions_ready_job", func(items ...*jobUpdate) []*jobUpdate { return nil })
	require.NotNil(t, q)
	t.Cleanup(test.MockVariableValue(&jobEmitterQueue, q))
}

func stickyRunner(t *testing.T, id int64) *actions_model.ActionRunner {
	t.Helper()
	return unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunner{ID: id})
}

// pick lets the runner take a job and returns its ID, 0 if there was none for it.
func pick(t *testing.T, runnerID int64) int64 {
	t.Helper()
	task, err := CreateTaskForRunner(t.Context(), stickyRunner(t, runnerID), nil, nil)
	if IsNoTaskAvailable(err) {
		return 0
	}
	require.NoError(t, err)
	return task.JobID
}

func stickyRun(t *testing.T) *actions_model.ActionRun {
	t.Helper()
	return unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: stickyRunID})
}

func jobStatus(t *testing.T, id int64) actions_model.Status {
	t.Helper()
	return unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: id}).Status
}

func setOnline(t *testing.T, runnerID int64, at timeutil.TimeStamp) {
	t.Helper()
	_, err := db.GetEngine(t.Context()).Exec("UPDATE action_runner SET last_online = ? WHERE id = ?", at, runnerID)
	require.NoError(t, err)
}

func TestStickyRunners(t *testing.T) {
	t.Run("sticky jobs stay on the runner of the first one", func(t *testing.T) {
		prepareSticky(t)

		assert.EqualValues(t, stickyBuild, pick(t, stickyRunnerA))
		assert.EqualValues(t, stickyRunnerA, stickyRun(t).StickyRunnerID)

		// another free runner only gets the job that isn't sticky
		assert.EqualValues(t, stickyLint, pick(t, stickyRunnerB))
		assert.Zero(t, pick(t, stickyRunnerB))
		assert.Zero(t, pick(t, stickyPod))

		assert.EqualValues(t, stickyTest, pick(t, stickyRunnerA))
		assert.EqualValues(t, stickyRunnerA, stickyRun(t).StickyRunnerID)
	})

	t.Run("an ephemeral runner pins nothing", func(t *testing.T) {
		prepareSticky(t)

		assert.EqualValues(t, stickyBuild, pick(t, stickyPod))
		assert.Zero(t, stickyRun(t).StickyRunnerID)
		assert.EqualValues(t, stickyTest, pick(t, stickyRunnerB))
		assert.EqualValues(t, stickyRunnerB, stickyRun(t).StickyRunnerID)
	})

	t.Run("a sticky pick lets the runner ask again", func(t *testing.T) {
		prepareSticky(t)

		before, err := actions_model.GetTasksVersionByScope(t.Context(), 2, 0)
		require.NoError(t, err)
		assert.EqualValues(t, stickyBuild, pick(t, stickyRunnerA))
		after, err := actions_model.GetTasksVersionByScope(t.Context(), 2, 0)
		require.NoError(t, err)
		assert.Greater(t, after, before)
	})

	t.Run("an online runner keeps its jobs", func(t *testing.T) {
		prepareSticky(t)
		assert.EqualValues(t, stickyBuild, pick(t, stickyRunnerA))
		setOnline(t, stickyRunnerA, timeutil.TimeStampNow())

		require.NoError(t, ReleaseLostStickyRuns(t.Context()))
		assert.Equal(t, actions_model.StatusWaiting, jobStatus(t, stickyTest))
		assert.EqualValues(t, stickyRunnerA, stickyRun(t).StickyRunnerID)
		assert.Empty(t, stickyRun(t).PreExecutionWarningCodes)
	})

	t.Run("a runner offline for less than STICKY_RUNNER_LOST_AFTER keeps its jobs", func(t *testing.T) {
		prepareSticky(t)
		assert.EqualValues(t, stickyBuild, pick(t, stickyRunnerA))
		// offline by RunnerOfflineTime, but not for long
		setOnline(t, stickyRunnerA, timeutil.TimeStampNow().AddDuration(-actions_model.RunnerOfflineTime-time.Minute))

		require.NoError(t, ReleaseLostStickyRuns(t.Context()))
		assert.Equal(t, actions_model.StatusWaiting, jobStatus(t, stickyTest))
		assert.Empty(t, stickyRun(t).PreExecutionWarningCodes)
	})

	t.Run("a restart of this instance doesn't hold a lost runner", func(t *testing.T) {
		prepareSticky(t)
		assert.EqualValues(t, stickyBuild, pick(t, stickyRunnerA))
		// another instance served the runners all along: when this one has just started doesn't matter
		setOnline(t, stickyRunnerA, timeutil.TimeStampNow().AddDuration(-time.Hour))
		defer test.MockVariableValue(&setting.AppStartTime, time.Now().Add(-time.Minute))()

		require.NoError(t, ReleaseLostStickyRuns(t.Context()))
		assert.Equal(t, actions_model.StatusFailure, jobStatus(t, stickyTest))
	})

	t.Run("a pin moves the run's version, so a copy read before it can't undo it", func(t *testing.T) {
		prepareSticky(t)
		// the run has started (e.g. with a job that isn't sticky), so the pick has nothing else to change on it
		_, err := db.GetEngine(t.Context()).Exec("UPDATE action_run SET started = ?, status = ? WHERE id = ?", timeutil.TimeStampNow(), actions_model.StatusRunning, stickyRunID)
		require.NoError(t, err)
		stale := stickyRun(t)
		assert.EqualValues(t, stickyBuild, pick(t, stickyRunnerA))
		require.ErrorIs(t, actions_model.UpdateRun(t.Context(), stale), actions_model.ErrActionRunOutOfDate)
		assert.EqualValues(t, stickyRunnerA, stickyRun(t).StickyRunnerID)
	})

	t.Run("a runner that read the run before it was released doesn't pin it again", func(t *testing.T) {
		for name, before := range map[string]bool{"before the pin": true, "after the pin": false} {
			t.Run(name, func(t *testing.T) {
				prepareSticky(t)
				_, err := db.GetEngine(t.Context()).Exec("UPDATE action_run_job SET sticky = ? WHERE sticky <> 0", actions_model.StickyFallback)
				require.NoError(t, err)
				var stale *actions_model.ActionRun
				if before {
					stale = stickyRun(t)
				}
				assert.EqualValues(t, stickyBuild, pick(t, stickyRunnerA))
				if !before {
					stale = stickyRun(t)
				}
				setOnline(t, stickyRunnerA, 1)
				require.NoError(t, ReleaseLostStickyRuns(t.Context()))
				require.Contains(t, stickyRun(t).PreExecutionWarningCodes, actions_model.WarningCodeStickyRunnerReleased)
				setOnline(t, stickyRunnerB, timeutil.TimeStampNow())

				// runner B, with its copy from before the release, would pin the run: it has to read it again
				pinned, err := actions_model.ClaimStickyRun(t.Context(), stale, stickyRunner(t, stickyRunnerB))
				require.ErrorIs(t, err, actions_model.ErrNoJobUpdated)
				assert.False(t, pinned)
				assert.Zero(t, stickyRun(t).StickyRunnerID, "a run is pinned once per attempt")
			})
		}
	})

	lost := map[string]struct {
		reason string
		lose   func(t *testing.T)
	}{
		"deleted": {"deleted", func(t *testing.T) {
			require.NoError(t, actions_model.DeleteRunner(t.Context(), stickyRunner(t, stickyRunnerA)))
		}},
		"offline": {"offline", func(t *testing.T) {
			setOnline(t, stickyRunnerA, timeutil.TimeStampNow().AddDuration(-setting.Actions.StickyRunnerLostAfter-time.Second))
		}},
		"after a transfer": {"scope", func(t *testing.T) {
			// the organization runner no longer serves the repository of the run
			setOnline(t, stickyRunnerA, timeutil.TimeStampNow())
			_, err := db.GetEngine(t.Context()).Exec("UPDATE repository SET owner_id = 3 WHERE id = 62")
			require.NoError(t, err)
		}},
		"without the labels": {"labels", func(t *testing.T) {
			setOnline(t, stickyRunnerA, timeutil.TimeStampNow())
			_, err := db.GetEngine(t.Context()).Exec(`UPDATE action_run_job SET runs_on = '["arm64"]' WHERE id = ?`, stickyTest)
			require.NoError(t, err)
		}},
	}
	for name, tc := range lost {
		t.Run("runner "+name+": the waiting sticky jobs fail", func(t *testing.T) {
			prepareSticky(t)
			assert.EqualValues(t, stickyBuild, pick(t, stickyRunnerA))
			tc.lose(t)

			require.NoError(t, ReleaseLostStickyRuns(t.Context()))
			assert.Equal(t, actions_model.StatusFailure, jobStatus(t, stickyTest))
			assert.Equal(t, actions_model.StatusWaiting, jobStatus(t, stickyLint), "a job that isn't sticky is left alone")
			run := stickyRun(t)
			assert.Equal(t, []actions_model.PreExecutionWarning{actions_model.WarningCodeStickyRunnerLost}, run.PreExecutionWarningCodes)
			assert.Equal(t, [][]any{{tc.reason, "test"}}, run.PreExecutionWarningDetails)
			assert.True(t, run.IsValid(), "the run can be rerun")

			// a second pass changes nothing
			require.NoError(t, ReleaseLostStickyRuns(t.Context()))
			assert.Len(t, stickyRun(t).PreExecutionWarningCodes, 1)
		})
	}

	t.Run("fallback any: the jobs go to the next runner", func(t *testing.T) {
		prepareSticky(t)
		_, err := db.GetEngine(t.Context()).Exec("UPDATE action_run_job SET sticky = ? WHERE sticky <> 0", actions_model.StickyFallback)
		require.NoError(t, err)
		assert.EqualValues(t, stickyBuild, pick(t, stickyRunnerA))
		setOnline(t, stickyRunnerA, 1)

		require.NoError(t, ReleaseLostStickyRuns(t.Context()))
		run := stickyRun(t)
		assert.Zero(t, run.StickyRunnerID)
		assert.Equal(t, []actions_model.PreExecutionWarning{actions_model.WarningCodeStickyRunnerReleased}, run.PreExecutionWarningCodes)
		assert.Equal(t, actions_model.StatusWaiting, jobStatus(t, stickyTest))

		assert.Equal(t, [][]any{{"offline", "test"}}, run.PreExecutionWarningDetails)
		assert.Equal(t, actions_model.StatusWaiting, jobStatus(t, stickyTest))

		assert.EqualValues(t, stickyTest, pick(t, stickyRunnerB))
		assert.Zero(t, stickyRun(t).StickyRunnerID, "a run is pinned once per attempt, so it doesn't move from runner to runner")
	})

	t.Run("a runner that read the run before another pinned it can't take a sticky job", func(t *testing.T) {
		prepareSticky(t)
		// the pin of runner A commits after B and the ephemeral pod read the run unpinned
		staleB, stalePod := stickyRun(t), stickyRun(t)
		pinned, err := actions_model.ClaimStickyRun(t.Context(), stickyRun(t), stickyRunner(t, stickyRunnerA))
		require.NoError(t, err)
		assert.True(t, pinned)

		_, err = actions_model.ClaimStickyRun(t.Context(), staleB, stickyRunner(t, stickyRunnerB))
		require.ErrorIs(t, err, actions_model.ErrNoJobUpdated, "another runner can't pin it")
		_, err = actions_model.ClaimStickyRun(t.Context(), stalePod, stickyRunner(t, stickyPod))
		require.ErrorIs(t, err, actions_model.ErrNoJobUpdated, "an ephemeral runner can't take a sticky job of a pinned run")
		pinned, err = actions_model.ClaimStickyRun(t.Context(), stickyRun(t), stickyRunner(t, stickyRunnerA))
		require.NoError(t, err)
		assert.False(t, pinned, "the pinned runner can, and the run stays pinned")
		assert.EqualValues(t, stickyRunnerA, stickyRun(t).StickyRunnerID)
	})
}

func TestConvertStickyJobs(t *testing.T) {
	sws, err := actions_module.JobParser([]byte(`
on: push
jobs:
  plain:
    runs-on: docker
    steps: [{run: echo}]
  build:
    runs-on: docker
    sticky: true
    steps: [{run: echo}]
  test:
    runs-on: docker
    needs: build
    sticky: {fallback: any}
    steps: [{run: echo}]
`))
	require.NoError(t, err)
	jobs, err := convertSingleWorkflowToJobs(&actions_model.ActionRun{ID: 1, RepoID: 62}, sws)
	require.NoError(t, err)
	got := map[actions_model.JobIdentifier]actions_model.StickyMode{}
	for _, job := range jobs {
		got[job.JobID] = job.Sticky
		assert.NotContains(t, string(job.WorkflowPayload), "sticky", "the runner gets no sticky key")
	}
	assert.Equal(t, map[actions_model.JobIdentifier]actions_model.StickyMode{
		"plain": actions_model.StickyNone,
		"build": actions_model.StickyFail,
		"test":  actions_model.StickyFallback,
	}, got)
}

// A sticky job whose matrix waits for another job is still sticky once it is expanded.
func TestStickyMatrixExpansion(t *testing.T) {
	defer unittest.OverrideFixtures("services/actions/Test_checkJobsOfRun")()
	require.NoError(t, unittest.PrepareTestDatabase())
	_, err := db.GetEngine(t.Context()).Exec("UPDATE action_run_job SET sticky = ? WHERE run_id = 900 AND status = ?", actions_model.StickyFallback, actions_model.StatusBlocked)
	require.NoError(t, err)

	require.NoError(t, checkJobsOfRun(t.Context(), 900, 0))

	jobs, err := actions_model.GetRunJobsByRunID(t.Context(), 900)
	require.NoError(t, err)
	require.Len(t, jobs, 4)
	for _, job := range jobs {
		if job.Name == "define-matrix" {
			assert.Equal(t, actions_model.StickyNone, job.Sticky)
		} else {
			assert.Equal(t, actions_model.StickyFallback, job.Sticky, job.Name)
		}
	}
}
