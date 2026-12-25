// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/modules/testresults"
	"forgejo.org/modules/util"
)

const (
	// MaxTestReportSize is the size of one uploaded test result file.
	MaxTestReportSize = 8 << 20
	// MaxTestReportsPerTask is how many files one task may upload.
	MaxTestReportsPerTask = 50
	// MaxTestCasesPerTask is how many test cases one task may upload, over all its files.
	MaxTestCasesPerTask = 50000
	// MaxTestTextBytesPerTask bounds the failure messages and details one task stores.
	MaxTestTextBytesPerTask = 50 << 20
	// MaxTestCasesPerRun is how many test cases all tasks of a run (all jobs and attempts) may upload.
	MaxTestCasesPerRun = 200000
	// MaxTestTextBytesPerRun bounds the failure messages and details of all tasks of a run.
	MaxTestTextBytesPerRun = 200 << 20
)

var testReportLimits = actions_model.TestReportLimits{
	ReportsPerTask:   MaxTestReportsPerTask,
	CasesPerTask:     MaxTestCasesPerTask,
	TextBytesPerTask: MaxTestTextBytesPerTask,
	CasesPerRun:      MaxTestCasesPerRun,
	TextBytesPerRun:  MaxTestTextBytesPerRun,
}

var (
	ErrTestReportTooLarge = util.NewInvalidArgumentErrorf("the test result file is larger than %d bytes", MaxTestReportSize)
	ErrTestReportLimit    = util.NewInvalidArgumentErrorf("the job or its run reached the limit of test results: %d files and %d test cases per job, %d test cases per run, and %d MiB of messages per job and %d MiB per run",
		MaxTestReportsPerTask, MaxTestCasesPerTask, MaxTestCasesPerRun, MaxTestTextBytesPerTask>>20, MaxTestTextBytesPerRun>>20)
)

// contentTypeHint ends the message of a file that isn't read as JUnit XML: a form content type sends no body.
const contentTypeHint = " (send the file with Content-Type: application/xml, not application/x-www-form-urlencoded)"

// ImportTestReport reads a JUnit XML file r uploaded by the running task and stores it with the task's job. Test
// results are not counted in quotas yet.
func ImportTestReport(ctx context.Context, task *actions_model.ActionTask, name string, r io.Reader) (*actions_model.ActionTestReport, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxTestReportSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxTestReportSize {
		return nil, ErrTestReportTooLarge
	}
	cases, err := testresults.ParseJUnit(ctx, bytes.NewReader(data), testresults.DefaultLimits)
	if err != nil {
		if errors.Is(err, testresults.ErrNotJUnit) {
			return nil, fmt.Errorf("%w: %w%s", util.ErrInvalidArgument, err, contentTypeHint)
		}
		if errors.Is(err, testresults.ErrTooManyCases) ||
			errors.Is(err, testresults.ErrTooDeep) || errors.Is(err, testresults.ErrTimeout) {
			return nil, fmt.Errorf("%w: %w", util.ErrInvalidArgument, err)
		}
		return nil, err
	}

	if err := task.LoadJob(ctx); err != nil {
		return nil, err
	}
	if err := task.Job.LoadRun(ctx); err != nil {
		return nil, err
	}
	name = util.StripControl(strings.TrimSpace(name))
	if len(name) > 255 {
		name = strings.ToValidUTF8(name[:255], "")
	}
	report, ok, err := actions_model.InsertTestReport(ctx, task, task.Job.Run, name, cases, testReportLimits)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrTestReportLimit
	}
	return report, nil
}
