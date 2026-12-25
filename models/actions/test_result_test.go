// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"testing"
	"time"

	"forgejo.org/models/unittest"
	"forgejo.org/modules/testresults"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTestResults(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()

	run := &ActionRun{ID: 1001, WorkflowID: "ci.yml", CommitSHA: "abc"}
	otherCommit := &ActionRun{ID: 1002, WorkflowID: "ci.yml", CommitSHA: "def"}
	otherWorkflow := &ActionRun{ID: 1003, WorkflowID: "lint.yml", CommitSHA: "abc"}
	task := func(id int64) *ActionTask {
		return &ActionTask{ID: id, JobID: id, RepoID: 1, Job: &ActionRunJob{JobID: "unit", Name: "unit (linux)"}}
	}
	limits := TestReportLimits{ReportsPerTask: 2, CasesPerTask: 6, TextBytesPerTask: 1 << 20, CasesPerRun: 100, TextBytesPerRun: 1 << 20}
	key := func(name string) string { return TestCaseKey("unit", "unit (linux)", "s", name) }
	c := func(name string, s testresults.Status) testresults.Case {
		return testresults.Case{Suite: "s", Name: name, Status: s, Duration: 1500 * time.Millisecond}
	}

	report, ok, err := InsertTestReport(ctx, task(1), run, "a", []testresults.Case{
		c("flaky", testresults.StatusFailed), c("stable", testresults.StatusPassed), c("errors", testresults.StatusError), c("skip", testresults.StatusSkipped),
	}, limits)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, 4, report.Total)
	assert.Equal(t, 2, report.Failed)
	assert.Equal(t, int64(6000), report.Duration)

	// the case limit counts every report of the task
	_, ok, err = InsertTestReport(ctx, task(1), run, "b", []testresults.Case{c("x", 4), c("y", 4), c("z", 4)}, limits)
	require.NoError(t, err)
	assert.False(t, ok)
	_, ok, err = InsertTestReport(ctx, task(1), run, "b", []testresults.Case{c("x", 4)}, limits)
	require.NoError(t, err)
	assert.True(t, ok)
	_, ok, err = InsertTestReport(ctx, task(1), run, "c", nil, limits)
	require.NoError(t, err)
	assert.False(t, ok, "the report limit")

	// a rerun passes it on the same commit; other commits and workflows don't count
	for _, r := range []struct {
		task int64
		run  *ActionRun
		s    testresults.Status
	}{{2, run, testresults.StatusPassed}, {3, otherCommit, testresults.StatusFailed}, {4, otherWorkflow, testresults.StatusPassed}} {
		_, _, err = InsertTestReport(ctx, task(r.task), r.run, "", []testresults.Case{c("flaky", r.s), c("errors", testresults.StatusFailed)}, limits)
		require.NoError(t, err)
	}

	// another matrix leg of the job and a fork pull request run fail it on the same commit
	windows := task(5)
	windows.Job.Name = "unit (windows)"
	fork := task(6)
	fork.IsForkPullRequest = true
	for _, tk := range []*ActionTask{windows, fork} {
		_, ok, err = InsertTestReport(ctx, tk, run, "", []testresults.Case{c("stable", testresults.StatusFailed)}, limits)
		require.NoError(t, err)
		require.True(t, ok)
	}

	flaky, err := FlakyTestCaseKeys(ctx, 1, "ci.yml", "abc", []string{key("flaky"), key("stable"), key("errors")})
	require.NoError(t, err)
	assert.Equal(t, []string{key("flaky")}, flaky.Values())

	summary, err := GetTestSummary(ctx, []int64{1, 2})
	require.NoError(t, err)
	assert.Equal(t, TestSummary{Reports: 3, Total: 7, Failed: 3, Skipped: 1, Passed: 3, Duration: 10500}, *summary)

	cases, total, err := FindTestCases(ctx, FindTestCasesOptions{TaskIDs: []int64{1}})
	require.NoError(t, err)
	assert.EqualValues(t, 5, total)
	assert.Equal(t, testresults.StatusFailed, cases[0].Status, "failures first")
	assert.Equal(t, testresults.StatusPassed, cases[4].Status)

	history, err := FindTestCaseHistory(ctx, 1, "ci.yml", key("flaky"), 10)
	require.NoError(t, err)
	require.Len(t, history, 3)
	assert.Equal(t, "def", history[0].CommitSHA, "newest first")
	history, err = FindTestCaseHistory(ctx, 1, "ci.yml", key("stable"), 10)
	require.NoError(t, err)
	assert.Len(t, history, 1, "neither the windows leg nor the fork")

	// the text budget counts messages and details of the task, then of the run
	limits.TextBytesPerTask = 10
	big := testresults.Case{Name: "big", Status: testresults.StatusFailed, Message: "12345", Details: "678901"}
	_, ok, err = InsertTestReport(ctx, task(7), otherCommit, "", []testresults.Case{big}, limits)
	require.NoError(t, err)
	assert.False(t, ok)
	limits.TextBytesPerTask, limits.TextBytesPerRun = 1<<20, 10
	_, ok, err = InsertTestReport(ctx, task(7), otherCommit, "", []testresults.Case{big}, limits)
	require.NoError(t, err)
	assert.False(t, ok)
	limits.TextBytesPerRun, limits.CasesPerRun = 1<<20, 2
	_, ok, err = InsertTestReport(ctx, task(7), otherCommit, "", []testresults.Case{c("x", 4), c("y", 4)}, limits)
	require.NoError(t, err)
	assert.False(t, ok, "the run already has 2 cases")

	require.NoError(t, DeleteTestResultsOfRun(ctx, run.ID))
	unittest.AssertNotExistsBean(t, &ActionTestCase{RunID: run.ID})
	unittest.AssertNotExistsBean(t, &ActionTestReport{RunID: run.ID})
	unittest.AssertExistsIf(t, true, &ActionTestReport{RunID: otherCommit.ID})
}
