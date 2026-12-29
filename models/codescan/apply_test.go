// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package codescan_test

import (
	"context"
	"fmt"
	"testing"

	codescan_model "forgejo.org/models/codescan"
	"forgejo.org/models/db"
	"forgejo.org/models/unittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	commit1 = "1111111111111111111111111111111111111111"
	commit2 = "2222222222222222222222222222222222222222"
	commit3 = "3333333333333333333333333333333333333333"
)

func upload(t *testing.T, tool, ref, category, commit string, findings ...*codescan_model.Finding) *codescan_model.ApplyResult {
	t.Helper()
	a := &codescan_model.Analysis{RepoID: 1, AnalysisKey: codescan_model.AnalysisKey(tool, ref, category), ToolName: tool, Ref: ref, Category: category, CommitSHA: commit, ResultsCount: len(findings)}
	var res *codescan_model.ApplyResult
	require.NoError(t, db.WithTx(t.Context(), func(ctx context.Context) error {
		var err error
		res, err = codescan_model.ApplyAnalysis(ctx, a, findings)
		return err
	}))
	return res
}

func finding(rule, fp string, line int) *codescan_model.Finding {
	return &codescan_model.Finding{RuleID: rule, Fingerprint: fp, Level: "error", Path: "main.go", StartLine: line, EndLine: line, Message: "m"}
}

func alertOf(t *testing.T, index int64) *codescan_model.Alert {
	t.Helper()
	a, err := codescan_model.GetAlert(t.Context(), 1, index)
	require.NoError(t, err)
	return a
}

func TestAlertLifecycle(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	const main = "refs/heads/main"

	res := upload(t, "semgrep", main, "", commit1, finding("r1", "fa", 3), finding("r2", "fb", 5), finding("r1", "fa", 9))
	assert.Equal(t, &codescan_model.ApplyResult{New: 2}, res, "the repeated finding is one alert")
	a1, a2 := alertOf(t, 1), alertOf(t, 2)
	assert.Equal(t, "r1", a1.RuleID)
	assert.Equal(t, 3, a1.StartLine, "the first place is kept")
	assert.Equal(t, commit1, a1.FirstSeenCommit)
	assert.Equal(t, commit1, a1.CommitSHA)
	assert.Equal(t, codescan_model.StateOpen, a2.State)

	// the same upload again changes nothing; another tool with the same fingerprint is another alert
	assert.Equal(t, &codescan_model.ApplyResult{}, upload(t, "semgrep", main, "", commit1, finding("r1", "fa", 3), finding("r2", "fb", 5)))
	assert.Equal(t, &codescan_model.ApplyResult{New: 1}, upload(t, "trivy", main, "", commit1, finding("r1", "fa", 3)))

	// r2 is gone in the next analysis of the key: fixed in its commit; r1 moved
	assert.Equal(t, &codescan_model.ApplyResult{Fixed: 1}, upload(t, "semgrep", main, "", commit2, finding("r1", "fa", 4)))
	a1, a2 = alertOf(t, 1), alertOf(t, 2)
	assert.Equal(t, 4, a1.StartLine)
	assert.Equal(t, commit2, a1.CommitSHA)
	assert.Equal(t, codescan_model.StateFixed, a2.State)
	assert.Equal(t, commit2, a2.FixedCommit)
	assert.NotZero(t, a2.FixedUnix)
	assert.Equal(t, codescan_model.StateOpen, alertOf(t, 3).State, "another tool's analysis doesn't fix it")

	// an analysis of another ref or category doesn't fix the alerts of main; an alert open on two refs stays open
	// until both stop reporting it
	assert.Equal(t, &codescan_model.ApplyResult{}, upload(t, "semgrep", "refs/heads/dev", "", commit2, finding("r1", "fa", 4)))
	assert.Equal(t, &codescan_model.ApplyResult{}, upload(t, "semgrep", main, "web/", commit2))
	assert.Equal(t, &codescan_model.ApplyResult{}, upload(t, "semgrep", main, "", commit3))
	assert.Equal(t, codescan_model.StateOpen, alertOf(t, 1).State, "still reported on dev")
	assert.Equal(t, &codescan_model.ApplyResult{Fixed: 1}, upload(t, "semgrep", "refs/heads/dev", "", commit3))
	assert.Equal(t, codescan_model.StateFixed, alertOf(t, 1).State)
	instances, err := codescan_model.GetInstances(t.Context(), alertOf(t, 1).ID)
	require.NoError(t, err)
	require.Len(t, instances, 2)
	assert.Equal(t, "refs/heads/dev", instances[0].Ref)
	assert.Equal(t, commit3, instances[0].FixedCommit)

	// reported again: reopened, the fix is forgotten
	assert.Equal(t, &codescan_model.ApplyResult{Reopened: 1}, upload(t, "semgrep", main, "", commit3, finding("r2", "fb", 5)))
	a2 = alertOf(t, 2)
	assert.Equal(t, codescan_model.StateOpen, a2.State)
	assert.Empty(t, a2.FixedCommit)
	assert.Equal(t, commit1, a2.FirstSeenCommit)

	counts, err := codescan_model.CountAlertsByState(t.Context(), 1, "")
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{"open": 2, "fixed": 1}, counts)
	tools, err := codescan_model.Tools(t.Context(), 1)
	require.NoError(t, err)
	assert.Equal(t, []string{"semgrep", "trivy"}, tools)
}

func TestDismissAndReopen(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	const main = "refs/heads/main"
	upload(t, "gosec", main, "", commit1, finding("G204", "fa", 3))

	before, err := codescan_model.DismissAlert(t.Context(), 1, 1, "false_positive", "test helper", 2)
	require.NoError(t, err)
	assert.Equal(t, codescan_model.StateOpen, before.State)
	a := alertOf(t, 1)
	assert.Equal(t, codescan_model.StateDismissed, a.State)
	assert.Equal(t, int64(2), a.DismissedByID)

	// a dismissed alert stays dismissed while analyses report it and when they stop
	upload(t, "gosec", main, "", commit2, finding("G204", "fa", 3))
	assert.Equal(t, codescan_model.StateDismissed, alertOf(t, 1).State)
	assert.Equal(t, &codescan_model.ApplyResult{}, upload(t, "gosec", main, "", commit3))
	a = alertOf(t, 1)
	assert.Equal(t, codescan_model.StateDismissed, a.State)
	assert.Equal(t, commit3, a.FixedCommit, "where it was fixed, for a reopen")

	// reopening: fixed, since no analysis reports it any more
	_, err = codescan_model.ReopenAlert(t.Context(), 1, 1)
	require.NoError(t, err)
	a = alertOf(t, 1)
	assert.Equal(t, codescan_model.StateFixed, a.State)
	assert.Empty(t, a.DismissedReason)
	assert.Zero(t, a.DismissedByID)
	_, err = codescan_model.ReopenAlert(t.Context(), 1, 1)
	require.ErrorIs(t, err, codescan_model.ErrAlertState, "only a dismissed alert is reopened")

	// reopened while reported: open
	upload(t, "gosec", main, "", commit3, finding("G204", "fa", 3))
	_, err = codescan_model.DismissAlert(t.Context(), 1, 1, "wont_fix", "", 2)
	require.NoError(t, err)
	_, err = codescan_model.ReopenAlert(t.Context(), 1, 1)
	require.NoError(t, err)
	assert.Equal(t, codescan_model.StateOpen, alertOf(t, 1).State)

	_, err = codescan_model.GetAlert(t.Context(), 2, 1)
	require.ErrorIs(t, err, codescan_model.ErrAlertNotExist, "another repository's number")
}

func TestAlertSearch(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	high := finding("r1", "fa", 1)
	high.SecuritySeverity = "high"
	note := finding("r2", "fb", 2)
	note.Level = "note"
	upload(t, "trivy", "refs/heads/main", "", commit1, high, note)
	upload(t, "trivy", "refs/heads/dev", "", commit1, high)
	find := func(opts *codescan_model.AlertSearchOptions) (rules []string) {
		opts.RepoID = 1
		alerts, err := db.Find[codescan_model.Alert](t.Context(), opts)
		require.NoError(t, err)
		for _, a := range alerts {
			rules = append(rules, a.RuleID)
		}
		return rules
	}
	assert.Equal(t, []string{"r2", "r1"}, find(&codescan_model.AlertSearchOptions{}), "newest first")
	assert.Equal(t, []string{"r1"}, find(&codescan_model.AlertSearchOptions{Severity: "high"}))
	assert.Equal(t, []string{"r2"}, find(&codescan_model.AlertSearchOptions{Severity: "note"}))
	assert.Empty(t, find(&codescan_model.AlertSearchOptions{Severity: "error"}), "a security severity wins over the level")
	assert.Equal(t, []string{"r1"}, find(&codescan_model.AlertSearchOptions{Ref: "refs/heads/dev"}))
	assert.Empty(t, find(&codescan_model.AlertSearchOptions{ToolName: "semgrep"}))
	assert.Empty(t, find(&codescan_model.AlertSearchOptions{State: codescan_model.StateFixed}))
}

// Many findings take numbers in order with batched inserts, and only the latest analysis of a key is kept.
func TestApplyBatches(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	const main = "refs/heads/main"
	var findings []*codescan_model.Finding
	for i := range 250 {
		findings = append(findings, finding("r", fmt.Sprintf("fp-%d", i), i+1))
	}
	assert.Equal(t, &codescan_model.ApplyResult{New: 250}, upload(t, "batch", main, "", commit1, findings...))
	for _, i := range []int{0, 99, 100, 249} {
		a := alertOf(t, int64(i+1))
		assert.Equal(t, fmt.Sprintf("fp-%d", i), a.Fingerprint)
		assert.Equal(t, 1, unittest.GetCount(t, &codescan_model.Instance{AlertID: a.ID}))
	}
	assert.Equal(t, &codescan_model.ApplyResult{Fixed: 250}, upload(t, "batch", main, "", commit2))
	assert.Equal(t, &codescan_model.ApplyResult{Reopened: 250}, upload(t, "batch", main, "", commit3, findings...))
	assert.Equal(t, 1, unittest.GetCount(t, &codescan_model.Analysis{RepoID: 1, AnalysisKey: codescan_model.AnalysisKey("batch", main, "")}))
	upload(t, "batch", main, "", commit3, finding("r", "fp-new", 1))
	assert.Equal(t, "fp-new", alertOf(t, 251).Fingerprint)
}

// With a ref, an alert is in its state on that ref: fixed on main while still open on a feature branch.
func TestAlertStateOnRef(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	const main, feature = "refs/heads/main", "refs/heads/feature"
	upload(t, "refs", main, "", commit1, finding("r", "fa", 1), finding("r", "fb", 2))
	upload(t, "refs", feature, "", commit1, finding("r", "fa", 1))
	upload(t, "refs", main, "", commit2, finding("r", "fb", 2))

	find := func(ref, state string) []int64 {
		alerts, err := db.Find[codescan_model.Alert](t.Context(), &codescan_model.AlertSearchOptions{RepoID: 1, Ref: ref, State: state})
		require.NoError(t, err)
		var idx []int64
		for _, a := range alerts {
			idx = append(idx, a.Index)
		}
		return idx
	}
	assert.Equal(t, []int64{2}, find(main, codescan_model.StateOpen))
	assert.Equal(t, []int64{1}, find(main, codescan_model.StateFixed))
	assert.Equal(t, []int64{1}, find(feature, codescan_model.StateOpen))
	assert.Empty(t, find(feature, codescan_model.StateFixed))
	assert.Equal(t, codescan_model.StateOpen, alertOf(t, 1).State, "open on a ref, so open")
	counts, err := codescan_model.CountAlertsByState(t.Context(), 1, main)
	require.NoError(t, err)
	assert.Equal(t, map[string]int64{"open": 1, "fixed": 1, "dismissed": 0}, counts)

	alerts, err := db.Find[codescan_model.Alert](t.Context(), &codescan_model.AlertSearchOptions{RepoID: 1, Ref: main})
	require.NoError(t, err)
	require.NoError(t, codescan_model.SetRefState(t.Context(), alerts, main))
	require.Len(t, alerts, 2)
	assert.Equal(t, codescan_model.StateOpen, alerts[0].State)
	assert.Equal(t, codescan_model.StateFixed, alerts[1].State)
	assert.Equal(t, commit2, alerts[1].FixedCommit)

	// a dismissal is on every ref
	_, err = codescan_model.DismissAlert(t.Context(), 1, 1, "wont_fix", "", 2)
	require.NoError(t, err)
	assert.Equal(t, []int64{1}, find(main, codescan_model.StateDismissed))
	assert.Equal(t, []int64{1}, find(feature, codescan_model.StateDismissed))
	assert.Empty(t, find(main, codescan_model.StateFixed))
	assert.Empty(t, find(feature, codescan_model.StateOpen))
}

// An alert fixed on a ref by several analyses (categories) is fixed there since the latest of them.
func TestSetRefStateLatestFixed(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	const main = "refs/heads/main"
	for _, category := range []string{"a", "b", "c"} {
		upload(t, "cats", main, category, commit1, finding("r", "fa", 1))
	}
	fixedIn := map[string]string{"a": commit1, "b": commit2, "c": commit3}
	for category, commit := range fixedIn {
		upload(t, "cats", main, category, commit)
	}
	alerts := []*codescan_model.Alert{alertOf(t, 1)}
	setTime := func(unix int, where string, args ...any) {
		_, err := db.GetEngine(t.Context()).Exec(append([]any{"UPDATE code_scanning_alert_instance SET updated_unix = ? WHERE alert_id = ?" + where, unix, alerts[0].ID}, args...)...)
		require.NoError(t, err)
	}
	for category, commit := range fixedIn { // whichever instance is the latest, in any order of the rows
		setTime(1000, "")
		setTime(3000, " AND analysis_key = ?", codescan_model.AnalysisKey("cats", main, category))
		require.NoError(t, codescan_model.SetRefState(t.Context(), alerts, main))
		assert.Equal(t, codescan_model.StateFixed, alerts[0].State)
		assert.Equal(t, commit, alerts[0].FixedCommit, category)
		assert.EqualValues(t, 3000, alerts[0].FixedUnix)
	}

	// fixed at the same time: the instance written last
	setTime(3000, "")
	require.NoError(t, codescan_model.SetRefState(t.Context(), alerts, main))
	assert.Equal(t, commit3, alerts[0].FixedCommit)

	// open again in one of them: open on the ref
	upload(t, "cats", main, "a", commit3, finding("r", "fa", 1))
	alerts = []*codescan_model.Alert{alertOf(t, 1)}
	require.NoError(t, codescan_model.SetRefState(t.Context(), alerts, main))
	assert.Equal(t, codescan_model.StateOpen, alerts[0].State)
	assert.Empty(t, alerts[0].FixedCommit)
}
