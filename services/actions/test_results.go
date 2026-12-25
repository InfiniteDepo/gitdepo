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
)

var (
	ErrTestReportTooLarge = util.NewInvalidArgumentErrorf("the test result file is larger than %d bytes", MaxTestReportSize)
	ErrTestReportLimit    = util.NewInvalidArgumentErrorf("the job uploaded at most %d test result files with at most %d test cases", MaxTestReportsPerTask, MaxTestCasesPerTask)
)

// ImportTestReport reads a JUnit XML file r uploaded by the running task and stores it with the task's job.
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
		if errors.Is(err, testresults.ErrNotJUnit) || errors.Is(err, testresults.ErrTooManyCases) ||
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
	report, ok, err := actions_model.InsertTestReport(ctx, task, task.Job.Run, name, cases, MaxTestReportsPerTask, MaxTestCasesPerTask)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrTestReportLimit
	}
	return report, nil
}
