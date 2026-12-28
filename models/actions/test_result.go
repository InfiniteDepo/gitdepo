// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"forgejo.org/models/db"
	"forgejo.org/modules/container"
	"forgejo.org/modules/testresults"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// ActionTestReport is one test result file a task uploaded.
type ActionTestReport struct {
	ID        int64
	RepoID    int64              `xorm:"index NOT NULL"`
	RunID     int64              `xorm:"index NOT NULL"`
	JobID     int64              `xorm:"NOT NULL"`
	TaskID    int64              `xorm:"index NOT NULL"`
	Name      string             `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	Total     int                `xorm:"NOT NULL DEFAULT 0"`
	Failed    int                `xorm:"NOT NULL DEFAULT 0"` // failures and errors
	Skipped   int                `xorm:"NOT NULL DEFAULT 0"`
	Passed    int                `xorm:"NOT NULL DEFAULT 0"`
	Duration  int64              `xorm:"NOT NULL DEFAULT 0"` // milliseconds, the sum of the cases
	TextBytes int64              `xorm:"NOT NULL DEFAULT 0"` // bytes of the stored messages and details
	Created   timeutil.TimeStamp `xorm:"created"`
}

// ActionTestCase is one test case of a report. WorkflowID and CommitSHA are copied from the run, so the history of a
// test (CaseKey) across runs of a workflow needs no join. The column order of the indexes follows the struct: commit is
// (repo_id, workflow_id, commit_sha, case_key).
type ActionTestCase struct {
	ID         int64
	ReportID   int64              `xorm:"index NOT NULL"`
	RunID      int64              `xorm:"index NOT NULL"`
	TaskID     int64              `xorm:"index NOT NULL"`
	RepoID     int64              `xorm:"index(history) index(commit) NOT NULL"`
	WorkflowID string             `xorm:"VARCHAR(255) index(history) index(commit) NOT NULL"`
	CommitSHA  string             `xorm:"VARCHAR(64) index(commit) NOT NULL"`
	CaseKey    string             `xorm:"VARCHAR(64) index(history) index(commit) NOT NULL"` // TestCaseKey
	FromFork   bool               `xorm:"NOT NULL DEFAULT false"`                            // of a fork pull request run: not in flaky detection or history
	Suite      string             `xorm:"TEXT"`
	Name       string             `xorm:"TEXT"`
	Status     testresults.Status `xorm:"NOT NULL"`
	Duration   int64              `xorm:"NOT NULL DEFAULT 0"` // milliseconds
	Message    string             `xorm:"TEXT"`
	Details    string             `xorm:"TEXT"`
	Created    timeutil.TimeStamp `xorm:"created"`

	Run *ActionRun `xorm:"-"`
}

func init() {
	db.RegisterModel(new(ActionTestReport))
	db.RegisterModel(new(ActionTestCase))
}

// TestCaseKey identifies a test across runs: the same test of the same job (its workflow job ID and its name, which
// holds the matrix values), so matrix legs and jobs that share test names are kept apart.
func TestCaseKey(jobID, jobName, suite, name string) string {
	sum := sha256.Sum256([]byte(jobID + "\x00" + jobName + "\x00" + suite + "\x00" + name))
	return hex.EncodeToString(sum[:])
}

// DurationOf reads a stored duration.
func (c *ActionTestCase) DurationOf() time.Duration {
	return time.Duration(c.Duration) * time.Millisecond
}

// TestReportLimits bound what the reports of one task and of one run may store.
type TestReportLimits struct {
	ReportsPerTask   int
	CasesPerTask     int
	TextBytesPerTask int64 // messages and details
	CasesPerRun      int
	TextBytesPerRun  int64
}

type testReportSums struct {
	Reports   int
	Cases     int
	TextBytes int64
}

func sumTestReports(ctx context.Context, col string, id int64) (*testReportSums, error) {
	sums := &testReportSums{}
	_, err := db.GetEngine(ctx).Table("action_test_report").Where(builder.Eq{col: id}).
		Select("COUNT(*) AS reports, COALESCE(SUM(total), 0) AS cases, COALESCE(SUM(text_bytes), 0) AS text_bytes").Get(sums)
	return sums, err
}

// InsertTestReport stores a report of task, whose Job must be loaded, with its cases, unless the report would take
// the task or the run over one of the limits. The task and run rows are locked first, so concurrent uploads count
// each other.
func InsertTestReport(ctx context.Context, task *ActionTask, run *ActionRun, name string, cases []testresults.Case, limits TestReportLimits) (*ActionTestReport, bool, error) {
	report := &ActionTestReport{RepoID: task.RepoID, RunID: run.ID, JobID: task.JobID, TaskID: task.ID, Name: name}
	rows := make([]*ActionTestCase, 0, len(cases))
	for _, c := range cases {
		report.Total++
		switch {
		case c.Status.IsFailure():
			report.Failed++
		case c.Status == testresults.StatusSkipped:
			report.Skipped++
		default:
			report.Passed++
		}
		ms := c.Duration.Milliseconds()
		report.Duration += ms
		report.TextBytes += int64(len(c.Message) + len(c.Details))
		rows = append(rows, &ActionTestCase{
			RunID: run.ID, TaskID: task.ID, RepoID: task.RepoID, WorkflowID: run.WorkflowID, CommitSHA: run.CommitSHA,
			FromFork: task.IsForkPullRequest, CaseKey: TestCaseKey(string(task.Job.JobID), task.Job.Name, c.Suite, c.Name),
			Suite: c.Suite, Name: c.Name, Status: c.Status, Duration: ms, Message: c.Message, Details: c.Details,
		})
	}

	ok := false
	err := db.WithTx(ctx, func(ctx context.Context) error {
		// the same order as task status updates: the task, then the run
		if _, err := db.GetEngine(ctx).Exec("UPDATE action_task SET id = id WHERE id = ?", task.ID); err != nil {
			return err
		}
		if _, err := db.GetEngine(ctx).Exec("UPDATE action_run SET id = id WHERE id = ?", run.ID); err != nil {
			return err
		}
		perTask, err := sumTestReports(ctx, "task_id", task.ID)
		if err != nil {
			return err
		}
		perRun, err := sumTestReports(ctx, "run_id", run.ID)
		if err != nil {
			return err
		}
		if perTask.Reports >= limits.ReportsPerTask || perTask.Cases+report.Total > limits.CasesPerTask ||
			perTask.TextBytes+report.TextBytes > limits.TextBytesPerTask ||
			perRun.Cases+report.Total > limits.CasesPerRun || perRun.TextBytes+report.TextBytes > limits.TextBytesPerRun {
			return nil
		}
		if err := db.Insert(ctx, report); err != nil {
			return err
		}
		for i := 0; i < len(rows); i += 500 {
			batch := rows[i:min(i+500, len(rows))]
			for _, r := range batch {
				r.ReportID = report.ID
			}
			if _, err := db.GetEngine(ctx).Insert(batch); err != nil {
				return err
			}
		}
		ok = true
		return nil
	})
	return report, ok, err
}

// TestSummary adds up the reports of some tasks.
type TestSummary struct {
	Reports  int
	Total    int
	Failed   int
	Skipped  int
	Passed   int
	Duration int64
}

// GetTestSummary adds up the reports of the tasks.
func GetTestSummary(ctx context.Context, taskIDs []int64) (*TestSummary, error) {
	s := &TestSummary{}
	if len(taskIDs) == 0 {
		return s, nil
	}
	_, err := db.GetEngine(ctx).Table("action_test_report").In("task_id", taskIDs).
		Select("COUNT(*) AS reports, COALESCE(SUM(total), 0) AS total, COALESCE(SUM(failed), 0) AS failed, " +
			"COALESCE(SUM(skipped), 0) AS skipped, COALESCE(SUM(passed), 0) AS passed, COALESCE(SUM(duration), 0) AS duration").
		Get(s)
	return s, err
}

// FindTestCasesOptions selects test cases of some tasks.
type FindTestCasesOptions struct {
	db.ListOptions
	TaskIDs  []int64
	Statuses []testresults.Status
	Keyword  string
}

func (opts FindTestCasesOptions) cond() builder.Cond {
	cond := builder.In("task_id", opts.TaskIDs)
	if len(opts.Statuses) > 0 {
		cond = cond.And(builder.In("status", opts.Statuses))
	}
	if opts.Keyword != "" {
		cond = cond.And(builder.Or(db.BuildCaseInsensitiveLike("name", opts.Keyword), db.BuildCaseInsensitiveLike("suite", opts.Keyword)))
	}
	return cond
}

// FindTestCases lists test cases of the tasks, failures first.
func FindTestCases(ctx context.Context, opts FindTestCasesOptions) ([]*ActionTestCase, int64, error) {
	if len(opts.TaskIDs) == 0 {
		return nil, 0, nil
	}
	var cases []*ActionTestCase
	sess := db.GetEngine(ctx).Where(opts.cond()).OrderBy("status ASC, id ASC")
	if opts.PageSize > 0 {
		sess = db.SetSessionPagination(sess, &opts)
	}
	count, err := sess.FindAndCount(&cases)
	return cases, count, err
}

// FlakyTestCaseKeys returns the keys among keys of the tests that both passed and failed on the commit, in any run
// of the workflow but fork pull request runs.
func FlakyTestCaseKeys(ctx context.Context, repoID int64, workflowID, commitSHA string, keys []string) (container.Set[string], error) {
	flaky := container.Set[string]{}
	for i := 0; i < len(keys); i += 500 {
		var found []string
		if err := db.GetEngine(ctx).Table("action_test_case").
			Where("repo_id = ? AND workflow_id = ? AND commit_sha = ? AND from_fork = ?", repoID, workflowID, commitSHA, false).
			In("case_key", keys[i:min(i+500, len(keys))]).
			GroupBy("case_key").
			Having(fmt.Sprintf("SUM(CASE WHEN status = %d THEN 1 ELSE 0 END) > 0 AND SUM(CASE WHEN status IN (%d, %d) THEN 1 ELSE 0 END) > 0",
				testresults.StatusPassed, testresults.StatusFailed, testresults.StatusError)).
			Cols("case_key").Find(&found); err != nil {
			return nil, err
		}
		flaky.AddMultiple(found...)
	}
	return flaky, nil
}

// FindTestCaseHistory returns the latest results of a test in runs of the workflow but fork pull request runs, newest
// first, with their runs.
func FindTestCaseHistory(ctx context.Context, repoID int64, workflowID, caseKey string, limit int) ([]*ActionTestCase, error) {
	var cases []*ActionTestCase
	if err := db.GetEngine(ctx).Where("repo_id = ? AND workflow_id = ? AND case_key = ? AND from_fork = ?", repoID, workflowID, caseKey, false).
		OrderBy("id DESC").Limit(limit).Find(&cases); err != nil {
		return nil, err
	}
	runIDs := container.FilterSlice(cases, func(c *ActionTestCase) (int64, bool) { return c.RunID, true })
	runs := make(map[int64]*ActionRun, len(runIDs))
	if err := db.GetEngine(ctx).In("id", runIDs).Find(&runs); err != nil {
		return nil, err
	}
	for _, c := range cases {
		c.Run = runs[c.RunID]
	}
	return cases, nil
}

// GetTestCaseOfRun returns a test case of the run, or an ErrNotExist.
func GetTestCaseOfRun(ctx context.Context, runID, id int64) (*ActionTestCase, error) {
	c := &ActionTestCase{}
	has, err := db.GetEngine(ctx).Where("id = ? AND run_id = ?", id, runID).Get(c)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, util.NewNotExistErrorf("test case %d of run %d does not exist", id, runID)
	}
	return c, nil
}

// DeleteTestResultsOfRun removes the reports and cases of the run.
func DeleteTestResultsOfRun(ctx context.Context, runID int64) error {
	if _, err := db.GetEngine(ctx).Where("run_id = ?", runID).Delete(new(ActionTestCase)); err != nil {
		return err
	}
	_, err := db.GetEngine(ctx).Where("run_id = ?", runID).Delete(new(ActionTestReport))
	return err
}
