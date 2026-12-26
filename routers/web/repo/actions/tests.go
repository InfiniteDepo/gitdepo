// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"errors"
	"net/http"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	"forgejo.org/modules/base"
	"forgejo.org/modules/container"
	"forgejo.org/modules/testresults"
	"forgejo.org/modules/util"
	"forgejo.org/services/context"
)

const (
	tplTests       base.TplName = "repo/actions/tests"
	tplTestHistory base.TplName = "repo/actions/test_history"

	testsPageSize    = 100
	testHistoryLimit = 50
)

var testStatusFilters = map[string][]testresults.Status{
	"failed":  {testresults.StatusFailed, testresults.StatusError},
	"skipped": {testresults.StatusSkipped},
	"passed":  {testresults.StatusPassed},
}

// latestTaskIDs returns the latest task of each job of the run, with the name of its job.
func latestTaskIDs(jobs []*actions_model.ActionRunJob) ([]int64, map[int64]string) {
	ids := make([]int64, 0, len(jobs))
	names := make(map[int64]string, len(jobs))
	for _, job := range jobs {
		if job.TaskID != 0 {
			ids = append(ids, job.TaskID)
			names[job.TaskID] = job.Name
		}
	}
	return ids, names
}

// runTestSummary adds up the test results of the run's latest attempts, for the run view.
func runTestSummary(ctx *context.Context, jobs []*actions_model.ActionRunJob) *actions_model.TestSummary {
	ids, _ := latestTaskIDs(jobs)
	summary, err := actions_model.GetTestSummary(ctx, ids)
	if err != nil {
		ctx.ServerError("GetTestSummary", err)
		return nil
	}
	return summary
}

// Tests lists the test results of a run, failures first.
func Tests(ctx *context.Context) {
	job, jobs := getRunJobs(ctx, ctx.ParamsInt64("run"), -1)
	if ctx.Written() {
		return
	}
	run := job.Run
	taskIDs, jobNames := latestTaskIDs(jobs)

	summary, err := actions_model.GetTestSummary(ctx, taskIDs)
	if err != nil {
		ctx.ServerError("GetTestSummary", err)
		return
	}

	status := ctx.FormString("status")
	if _, ok := testStatusFilters[status]; !ok {
		status = ""
	}
	keyword := ctx.FormTrim("q")
	page := max(ctx.FormInt("page"), 1)
	cases, total, err := actions_model.FindTestCases(ctx, actions_model.FindTestCasesOptions{
		ListOptions: db.ListOptions{Page: page, PageSize: testsPageSize},
		TaskIDs:     taskIDs,
		Statuses:    testStatusFilters[status],
		Keyword:     keyword,
	})
	if err != nil {
		ctx.ServerError("FindTestCases", err)
		return
	}
	keys := container.FilterSlice(cases, func(c *actions_model.ActionTestCase) (string, bool) { return c.CaseKey, true })
	flaky, err := actions_model.FlakyTestCaseKeys(ctx, run.RepoID, run.WorkflowID, run.CommitSHA, keys)
	if err != nil {
		ctx.ServerError("FlakyTestCaseKeys", err)
		return
	}

	ctx.Data["Title"] = ctx.Locale.TrString("actions.tests.title") + " - " + run.Title
	ctx.Data["PageIsActions"] = true
	ctx.Data["Run"] = run
	ctx.Data["TestSummary"] = summary
	ctx.Data["TestCases"] = cases
	ctx.Data["JobNames"] = jobNames
	ctx.Data["Flaky"] = flaky
	ctx.Data["CurStatus"] = status
	ctx.Data["Keyword"] = keyword

	pager := context.NewPagination(int(total), testsPageSize, page, 5)
	pager.AddParamString("status", status)
	pager.AddParamString("q", keyword)
	ctx.Data["Page"] = pager

	ctx.HTML(http.StatusOK, tplTests)
}

// TestHistory shows the latest results of a test of the run in runs of the same workflow.
func TestHistory(ctx *context.Context) {
	job, _ := getRunJobs(ctx, ctx.ParamsInt64("run"), -1)
	if ctx.Written() {
		return
	}
	run := job.Run
	tc, err := actions_model.GetTestCaseOfRun(ctx, run.ID, ctx.ParamsInt64("test"))
	if errors.Is(err, util.ErrNotExist) {
		ctx.NotFound("GetTestCaseOfRun", nil)
		return
	} else if err != nil {
		ctx.ServerError("GetTestCaseOfRun", err)
		return
	}
	history, err := actions_model.FindTestCaseHistory(ctx, run.RepoID, tc.WorkflowID, tc.CaseKey, testHistoryLimit)
	if err != nil {
		ctx.ServerError("FindTestCaseHistory", err)
		return
	}

	// a commit on which the test both passed and failed
	passed, failed := container.Set[string]{}, container.Set[string]{}
	counts := map[testresults.Status]int{}
	for _, h := range history {
		if h.Run != nil {
			h.Run.Repo = ctx.Repo.Repository
		}
		counts[h.Status]++
		if h.Status == testresults.StatusPassed {
			passed.Add(h.CommitSHA)
		} else if h.Status.IsFailure() {
			failed.Add(h.CommitSHA)
		}
	}
	flakyCommits := container.Set[string]{}
	for sha := range passed {
		if failed.Contains(sha) {
			flakyCommits.Add(sha)
		}
	}

	ctx.Data["Title"] = tc.Name + " - " + ctx.Locale.TrString("actions.tests.history")
	ctx.Data["PageIsActions"] = true
	ctx.Data["Run"] = run
	ctx.Data["TestCase"] = tc
	ctx.Data["History"] = history
	ctx.Data["FlakyCommits"] = flakyCommits
	ctx.Data["PassedCount"] = counts[testresults.StatusPassed]
	ctx.Data["FailedCount"] = counts[testresults.StatusFailed] + counts[testresults.StatusError]
	ctx.HTML(http.StatusOK, tplTestHistory)
}
