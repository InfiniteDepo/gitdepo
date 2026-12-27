// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	actions_model "forgejo.org/models/actions"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"

	runnerv1 "code.forgejo.org/forgejo/actions-proto/runner/v1"
	"github.com/stretchr/testify/assert"
)

// The sticky jobs of a run all go to the runner that took the first of them, even with another runner free; the
// others are left to any runner.
func TestActionsStickyRunner(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		session := loginUser(t, user2.Name)
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteUser)
		apiRepo := createActionsTestRepo(t, token, "actions-sticky", false)
		defer doAPIDeleteRepository(NewAPITestContext(t, user2.Name, apiRepo.Name, auth_model.AccessTokenScopeWriteUser))(t)

		runnerA := newMockRunner()
		runnerA.registerAsRepoRunner(t, user2.Name, apiRepo.Name, "sticky-a", []string{"ubuntu-latest"})
		runnerB := newMockRunner()
		runnerB.registerAsRepoRunner(t, user2.Name, apiRepo.Name, "sticky-b", []string{"ubuntu-latest"})
		idA := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunner{Name: "sticky-a", RepoID: apiRepo.ID}).ID

		treePath := ".forgejo/workflows/sticky.yml"
		opts := getWorkflowCreateFileOptions(user2, apiRepo.DefaultBranch, "create "+treePath, `on: push
jobs:
  build:
    runs-on: ubuntu-latest
    sticky: true
    steps: [{run: echo build}]
  build-docs:
    runs-on: ubuntu-latest
    sticky: true
    steps: [{run: echo docs}]
  package:
    runs-on: ubuntu-latest
    needs: [build, build-docs]
    sticky: true
    steps: [{run: echo package}]
`)
		createWorkflowFile(t, token, user2.Name, apiRepo.Name, treePath, opts)

		first := runnerA.fetchTask(t)
		assert.Nil(t, runnerB.maybeFetchTask(t), "the other sticky job waits for the first runner")
		job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{TaskID: first.Id})
		run := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: job.RunID})
		assert.Equal(t, idA, run.StickyRunnerID)

		// the run view tells why the waiting sticky job doesn't go to the free runner (jobs are listed in order)
		waiting := 1
		if job.JobID == "build-docs" {
			waiting = 0
		}
		req := NewRequest(t, "POST", fmt.Sprintf("/%s/%s/actions/runs/%d/jobs/%d", user2.Name, apiRepo.Name, run.Index, waiting))
		resp := session.MakeRequest(t, req, http.StatusOK)
		assert.Contains(t, resp.Body.String(), "Pinned to runner sticky-a")

		second := runnerA.fetchTask(t)
		success := &mockTaskOutcome{result: runnerv1.Result_RESULT_SUCCESS}
		runnerA.execTask(t, first, success)
		runnerA.execTask(t, second, success)
		assert.Eventually(t, func() bool {
			pkg := &actions_model.ActionRunJob{}
			has, err := db.GetEngine(db.DefaultContext).Where("run_id = ? AND job_id = 'package'", run.ID).Get(pkg)
			return err == nil && has && pkg.Status == actions_model.StatusWaiting
		}, 10*time.Second, 100*time.Millisecond)
		assert.Nil(t, runnerB.maybeFetchTask(t))
		third := runnerA.fetchTask(t)
		assert.EqualValues(t, "package", unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{TaskID: third.Id}).JobID)
		for _, task := range []int64{first.Id, second.Id, third.Id} {
			assert.Equal(t, idA, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: task}).RunnerID)
		}
	})
}

// The runner's strict schema doesn't know `sticky:`: a workflow with it is still listed as valid, offers its dispatch
// form and shows no error on its file page.
func TestActionsStickyWorkflowValid(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		session := loginUser(t, user2.Name)
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteUser)
		apiRepo := createActionsTestRepo(t, token, "actions-sticky-valid", false)
		defer doAPIDeleteRepository(NewAPITestContext(t, user2.Name, apiRepo.Name, auth_model.AccessTokenScopeWriteUser))(t)

		treePath := ".forgejo/workflows/sticky.yml"
		opts := getWorkflowCreateFileOptions(user2, apiRepo.DefaultBranch, "create "+treePath, `on: workflow_dispatch
jobs:
  build:
    runs-on: ubuntu-latest
    sticky: true
    steps: [{run: echo build}]
  test:
    runs-on: ubuntu-latest
    needs: build
    sticky: {fallback: any}
    steps: [{run: echo test}]
`)
		createWorkflowFile(t, token, user2.Name, apiRepo.Name, treePath, opts)

		resp := session.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/%s/%s/actions?workflow=sticky.yml", user2.Name, apiRepo.Name)), http.StatusOK)
		body := resp.Body.String()
		assert.NotContains(t, body, "Workflow config file is invalid")
		assert.Contains(t, body, `id="workflow_dispatch_dropdown"`)

		resp = session.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/%s/%s/src/branch/%s/%s", user2.Name, apiRepo.Name, apiRepo.DefaultBranch, treePath)), http.StatusOK)
		assert.NotContains(t, resp.Body.String(), "Workflow config file is invalid")
	})
}
