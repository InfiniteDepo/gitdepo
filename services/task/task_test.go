// Copyright 2025 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package task

import (
	"testing"
	"time"

	admin_model "forgejo.org/models/admin"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/migration"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateMigrateTask(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	user := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})

	t.Run("Transaction failure", func(t *testing.T) {
		defer unittest.SetFaultInjector(2)()

		task, err := CreateMigrateTask(t.Context(), user, user, 0, migration.MigrateOptions{
			CloneAddr:    "https://admin:password2@example.com",
			AuthPassword: "password",
			AuthToken:    "token",
			RepoName:     "migrate-test-2",
		})
		require.ErrorIs(t, err, unittest.ErrFaultInjected)
		require.Nil(t, task)

		unittest.AssertExistsIf(t, false, &admin_model.Task{})
	})

	t.Run("Normal", func(t *testing.T) {
		task, err := CreateMigrateTask(t.Context(), user, user, 0, migration.MigrateOptions{
			CloneAddr:    "https://admin:password@example.com",
			AuthPassword: "password",
			AuthToken:    "token",
			RepoName:     "migrate-test",
		})
		require.NoError(t, err)
		require.NotNil(t, task)

		config, err := task.MigrateConfig()
		require.NoError(t, err)
		require.NotNil(t, config)

		assert.Equal(t, "token", config.AuthToken)
		assert.Equal(t, "password", config.AuthPassword)
		assert.Equal(t, "https://admin:password@example.com", config.CloneAddr)
	})
}

func TestRetryMigrateTask(t *testing.T) {
	defer unittest.OverrideFixtures("services/task/fixtures/TestRetryMigrateTask/")()
	require.NoError(t, unittest.PrepareTestDatabase())

	t.Run("Migrate task does not exist", func(t *testing.T) {
		err := RetryMigrateTask(t.Context(), 100)
		require.ErrorIs(t, err, admin_model.ErrTaskDoesNotExist{RepoID: 100})
	})

	t.Run("Normal", func(t *testing.T) {
		// Override the task queue temporarily.
		called := false
		testQueue, err := queue.NewWorkerPoolQueueWithContext(t.Context(), "task", setting.QueueSettings{Type: "immediate"}, func(items ...*admin_model.Task) []*admin_model.Task {
			if assert.Len(t, items, 1) {
				assert.Empty(t, items[0].Message)
				assert.Equal(t, structs.TaskStatusQueued, items[0].Status)
				assert.EqualValues(t, 1002, items[0].ID)
			}
			called = true
			return nil
		}, true)
		require.NoError(t, err)
		defer test.MockVariableValue(&taskQueue, testQueue)()

		// Preconditions.
		unittest.AssertExistsIf(t, true, &repo_model.Repository{ID: 20})
		unittest.AssertExistsIf(t, true, &admin_model.Task{RepoID: 20, Status: structs.TaskStatusFailed})
		unittest.AssertExistsIf(t, true, &issues_model.Issue{RepoID: 20})
		unittest.AssertCount(t, &repo_model.RepoUnit{RepoID: 20}, 5)

		require.NoError(t, RetryMigrateTask(t.Context(), 20))

		// Verify queue was called.
		assert.True(t, called)
		// Verify some beans were NOT deleted.
		unittest.AssertExistsIf(t, true, &repo_model.Repository{ID: 20})
		unittest.AssertExistsIf(t, true, &admin_model.Task{RepoID: 20, Status: structs.TaskStatusQueued})
		unittest.AssertCount(t, &repo_model.RepoUnit{RepoID: 20}, 5)
		// Verify some beans were deleted.
		unittest.AssertExistsIf(t, false, &issues_model.Issue{RepoID: 20})
	})
}

// A migration left running by an instance that died can be retried once its heartbeat is stale (#23).
func TestRetryStaleMigrateTask(t *testing.T) {
	defer unittest.OverrideFixtures("services/task/fixtures/TestRetryMigrateTask/")()
	require.NoError(t, unittest.PrepareTestDatabase())

	pushed := 0
	testQueue, err := queue.NewWorkerPoolQueueWithContext(t.Context(), "task", setting.QueueSettings{Type: "immediate"}, func(items ...*admin_model.Task) []*admin_model.Task {
		pushed += len(items)
		return nil
	}, true)
	require.NoError(t, err)
	defer test.MockVariableValue(&taskQueue, testQueue)()

	setRunning := func(updated timeutil.TimeStamp) {
		_, err := db.GetEngine(t.Context()).Exec("UPDATE task SET status = ?, updated = ? WHERE id = 1002", structs.TaskStatusRunning, updated)
		require.NoError(t, err)
	}

	t.Run("Alive", func(t *testing.T) {
		setRunning(timeutil.TimeStampNow().AddDuration(-staleTaskAfter() + time.Minute))
		require.NoError(t, RetryMigrateTask(t.Context(), 20))
		assert.Zero(t, pushed)
		unittest.AssertExistsIf(t, true, &admin_model.Task{ID: 1002, Status: structs.TaskStatusRunning})
		unittest.AssertExistsIf(t, true, &issues_model.Issue{RepoID: 20})
	})

	t.Run("Heartbeat", func(t *testing.T) {
		setRunning(1)
		task := unittest.AssertExistsAndLoadBean(t, &admin_model.Task{ID: 1002})
		require.NoError(t, task.TouchTask(t.Context()))
		require.NoError(t, RetryMigrateTask(t.Context(), 20))
		assert.Zero(t, pushed, "a heartbeat keeps the run")
	})

	t.Run("No heartbeat yet", func(t *testing.T) {
		setRunning(0) // running since before the upgrade, or run by an older version: Cancel and Retry recover it
		require.NoError(t, RetryMigrateTask(t.Context(), 20))
		assert.Zero(t, pushed)
		unittest.AssertExistsIf(t, true, &admin_model.Task{ID: 1002, Status: structs.TaskStatusRunning})
	})

	t.Run("Stale", func(t *testing.T) {
		setRunning(timeutil.TimeStampNow().AddDuration(-staleTaskAfter() - time.Minute))
		require.NoError(t, RetryMigrateTask(t.Context(), 20))
		assert.Equal(t, 1, pushed)
		unittest.AssertExistsIf(t, true, &admin_model.Task{ID: 1002, Status: structs.TaskStatusQueued})
		unittest.AssertExistsIf(t, false, &issues_model.Issue{RepoID: 20})
	})

	t.Run("Claimed once", func(t *testing.T) {
		setRunning(1)
		task := unittest.AssertExistsAndLoadBean(t, &admin_model.Task{ID: 1002})
		cutoff := timeutil.TimeStampNow()
		claimed, err := admin_model.ClaimStaleTask(t.Context(), task, cutoff)
		require.NoError(t, err)
		assert.True(t, claimed)
		claimed, err = admin_model.ClaimStaleTask(t.Context(), task, cutoff)
		require.NoError(t, err)
		assert.False(t, claimed, "another retry already took it")
	})
}

// A run whose task a retry took over stores neither its result nor its error (#23): the new run owns the status.
func TestMigrateTaskTakenOver(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())

	task := &admin_model.Task{DoerID: 2, OwnerID: 2, RepoID: 1, Type: structs.TaskTypeMigrateRepo, Status: structs.TaskStatusQueued, PayloadContent: "{}"}
	require.NoError(t, admin_model.CreateTask(t.Context(), task))
	claimed, err := admin_model.ClaimTask(t.Context(), task)
	require.NoError(t, err)
	require.True(t, claimed)
	oldRun := *task

	// the old run's instance stops for a long time: a retry takes the task over and a new run claims it
	_, err = db.GetEngine(t.Context()).Exec("UPDATE task SET start_time = start_time - 1000, updated = 1 WHERE id = ?", task.ID)
	require.NoError(t, err)
	oldRun.StartTime -= 1000
	claimed, err = admin_model.ClaimStaleTask(t.Context(), &oldRun, timeutil.TimeStampNow())
	require.NoError(t, err)
	require.True(t, claimed)
	_, err = db.GetEngine(t.Context()).Exec("UPDATE task SET status = ?, message = '', end_time = 0 WHERE id = ?", structs.TaskStatusQueued, task.ID)
	require.NoError(t, err)
	newRun := *task
	claimed, err = admin_model.ClaimTask(t.Context(), &newRun)
	require.NoError(t, err)
	require.True(t, claimed)
	oldRun.Status = structs.TaskStatusRunning

	require.ErrorIs(t, oldRun.TouchTask(t.Context()), admin_model.ErrTaskTakenOver, "the old run's heartbeat stops it")
	require.ErrorIs(t, migration.CheckClaim(migration.WithClaimCheck(t.Context(), oldRun.CheckClaimed)), admin_model.ErrTaskTakenOver, "nor may it clear the repository")
	require.NoError(t, migration.CheckClaim(migration.WithClaimCheck(t.Context(), newRun.CheckClaimed)))
	require.NoError(t, newRun.TouchTask(t.Context()))
	require.ErrorIs(t, admin_model.FinishMigrateTask(t.Context(), &oldRun), admin_model.ErrTaskTakenOver)
	oldRun.Status, oldRun.Message = structs.TaskStatusFailed, "late error"
	require.ErrorIs(t, oldRun.UpdateColsIfClaimed(t.Context(), "status", "message", "end_time"), admin_model.ErrTaskTakenOver)

	stored := unittest.AssertExistsAndLoadBean(t, &admin_model.Task{ID: task.ID})
	assert.Equal(t, structs.TaskStatusRunning, stored.Status)
	assert.Equal(t, newRun.StartTime, stored.StartTime)
	assert.Empty(t, stored.Message)
	assert.Zero(t, stored.EndTime)

	// the new run still finishes
	require.NoError(t, admin_model.FinishMigrateTask(t.Context(), &newRun))
	assert.Equal(t, structs.TaskStatusFinished, unittest.AssertExistsAndLoadBean(t, &admin_model.Task{ID: task.ID}).Status)
}

// A queue may hand out a task twice (#23): only the run that claims the queued task runs it.
func TestMigrateTaskRunsOnce(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())

	task := &admin_model.Task{DoerID: 2, OwnerID: 2, RepoID: 1, Type: structs.TaskTypeMigrateRepo, Status: structs.TaskStatusQueued, PayloadContent: "{}"}
	require.NoError(t, admin_model.CreateTask(t.Context(), task))

	again := *task
	claimed, err := admin_model.ClaimTask(t.Context(), task)
	require.NoError(t, err)
	assert.True(t, claimed)
	claimed, err = admin_model.ClaimTask(t.Context(), &again)
	require.NoError(t, err)
	assert.False(t, claimed)

	// the second run leaves the running task alone: it neither finishes nor fails it
	require.NoError(t, runMigrateTask(t.Context(), &again))
	stored := unittest.AssertExistsAndLoadBean(t, &admin_model.Task{ID: task.ID})
	assert.Equal(t, structs.TaskStatusRunning, stored.Status)
	assert.Zero(t, stored.EndTime)
	assert.Equal(t, task.StartTime, stored.StartTime)
	assert.NotZero(t, stored.Updated, "claiming starts the heartbeat")
}
