// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package codescan

import (
	"context"

	"forgejo.org/models/db"
	"forgejo.org/modules/container"
	"forgejo.org/modules/timeutil"

	"xorm.io/builder"
)

// Finding is one result of an upload, as stored on its alert.
type Finding struct {
	RuleID, Fingerprint                        string
	RuleName, RuleDescription                  string
	Level, SecuritySeverity                    string
	Message, Path                              string
	StartLine, EndLine, StartColumn, EndColumn int
}

// ApplyResult counts what an upload changed.
type ApplyResult struct {
	New      int // alerts created
	Reopened int // fixed alerts reported again
	Fixed    int // alerts no longer reported by any analysis key
}

const chunk = 500

// ApplyAnalysis stores an analysis and updates the alerts of its tool: every finding opens its alert and its
// instance of the analysis key; every open instance of the key that the analysis doesn't report is fixed in its
// commit, and so is an alert left without an open instance. Findings with the same rule and fingerprint are one
// alert (the first one's place is kept). Call it in a transaction, with the repository's uploads serialized.
func ApplyAnalysis(ctx context.Context, a *Analysis, findings []*Finding) (*ApplyResult, error) {
	e := db.GetEngine(ctx)
	if _, err := e.Insert(a); err != nil {
		return nil, err
	}
	type key struct{ rule, fp string }
	var order []key
	byKey := make(map[key]*Finding, len(findings))
	for _, f := range findings {
		k := key{f.RuleID, f.Fingerprint}
		if _, ok := byKey[k]; !ok {
			byKey[k] = f
			order = append(order, k)
		}
	}

	alerts := make(map[key]*Alert, len(order))
	fps := make(container.Set[string], len(order))
	for _, k := range order {
		fps.Add(k.fp)
	}
	list := fps.Values()
	for i := 0; i < len(list); i += chunk {
		var rows []*Alert
		if err := e.Where(builder.Eq{"repo_id": a.RepoID, "tool_name": a.ToolName}.And(builder.In("fingerprint", list[i:min(i+chunk, len(list))]))).Find(&rows); err != nil {
			return nil, err
		}
		for _, r := range rows {
			alerts[key{r.RuleID, r.Fingerprint}] = r
		}
	}
	var instRows []*Instance
	if err := e.Where("repo_id = ? AND analysis_key = ?", a.RepoID, a.AnalysisKey).Find(&instRows); err != nil {
		return nil, err
	}
	instances := make(map[int64]*Instance, len(instRows))
	for _, in := range instRows {
		instances[in.AlertID] = in
	}

	res := &ApplyResult{}
	seen := make(container.Set[int64], len(order))
	for _, k := range order {
		f := byKey[k]
		alert := alerts[k]
		if alert == nil {
			idx, err := db.GetNextResourceIndex(ctx, "code_scanning_alert_index", a.RepoID)
			if err != nil {
				return nil, err
			}
			alert = &Alert{RepoID: a.RepoID, Index: idx, ToolName: a.ToolName, RuleID: f.RuleID, Fingerprint: f.Fingerprint, State: StateOpen, FirstSeenCommit: a.CommitSHA}
			setPlace(alert, a, f)
			alert.Ref, alert.CommitSHA = a.Ref, a.CommitSHA
			if _, err := e.Insert(alert); err != nil {
				return nil, err
			}
			res.New++
		} else {
			cols := []string{}
			if setPlace(alert, a, f) {
				cols = append(cols, "rule_name", "rule_description", "level", "security_severity", "tool_version", "message", "path", "start_line", "end_line", "start_column", "end_column", "ref", "commit_sha")
			}
			if alert.State == StateFixed {
				alert.State = StateOpen
				res.Reopened++
				cols = append(cols, "state")
			}
			if alert.FixedCommit != "" {
				alert.FixedCommit, alert.FixedUnix = "", 0
				cols = append(cols, "fixed_commit", "fixed_unix")
			}
			if len(cols) > 0 {
				if _, err := e.ID(alert.ID).Cols(cols...).Update(alert); err != nil {
					return nil, err
				}
			}
		}
		seen.Add(alert.ID)
		switch in := instances[alert.ID]; {
		case in == nil:
			if _, err := e.Insert(&Instance{AlertID: alert.ID, RepoID: a.RepoID, AnalysisKey: a.AnalysisKey, Ref: a.Ref, Category: a.Category, State: StateOpen}); err != nil {
				return nil, err
			}
		case in.State != StateOpen:
			if _, err := e.ID(in.ID).Cols("state", "fixed_commit").Update(&Instance{State: StateOpen}); err != nil {
				return nil, err
			}
		}
	}

	var gone []int64
	for _, in := range instRows {
		if in.State == StateOpen && !seen.Contains(in.AlertID) {
			gone = append(gone, in.AlertID)
		}
	}
	now := timeutil.TimeStampNow()
	for i := 0; i < len(gone); i += chunk {
		ids := gone[i:min(i+chunk, len(gone))]
		if _, err := e.Where(builder.Eq{"repo_id": a.RepoID, "analysis_key": a.AnalysisKey, "state": StateOpen}.And(builder.In("alert_id", ids))).
			Cols("state", "fixed_commit").Update(&Instance{State: StateFixed, FixedCommit: a.CommitSHA}); err != nil {
			return nil, err
		}
		noOpen := builder.NotExists(builder.Select("1").From("code_scanning_alert_instance").Where(builder.And(
			builder.Expr("code_scanning_alert_instance.alert_id = code_scanning_alert.id"), builder.Eq{"code_scanning_alert_instance.state": StateOpen},
		)))
		n, err := e.Where(builder.In("id", ids).And(builder.Eq{"state": StateOpen}, noOpen)).Cols("state", "fixed_commit", "fixed_unix").
			Update(&Alert{State: StateFixed, FixedCommit: a.CommitSHA, FixedUnix: now})
		if err != nil {
			return nil, err
		}
		res.Fixed += int(n)
		// a dismissal stays, but the alert records where it was fixed, for a reopen
		if _, err := e.Where(builder.In("id", ids).And(builder.Eq{"state": StateDismissed}, noOpen)).Cols("fixed_commit", "fixed_unix").
			NoAutoTime().Update(&Alert{FixedCommit: a.CommitSHA, FixedUnix: now}); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// setPlace sets the rule and place of a finding on an alert and tells whether anything changed; a changed place
// also takes the analysis's ref and commit, where that place is.
func setPlace(alert *Alert, a *Analysis, f *Finding) bool {
	before := *alert
	alert.RuleName, alert.RuleDescription, alert.Level, alert.SecuritySeverity = f.RuleName, f.RuleDescription, f.Level, f.SecuritySeverity
	alert.ToolVersion, alert.Message, alert.Path = a.ToolVersion, f.Message, f.Path
	alert.StartLine, alert.EndLine, alert.StartColumn, alert.EndColumn = f.StartLine, f.EndLine, f.StartColumn, f.EndColumn
	if alert.RuleName != before.RuleName || alert.RuleDescription != before.RuleDescription || alert.Level != before.Level ||
		alert.SecuritySeverity != before.SecuritySeverity || alert.ToolVersion != before.ToolVersion || alert.Message != before.Message ||
		alert.Path != before.Path || alert.StartLine != before.StartLine || alert.EndLine != before.EndLine ||
		alert.StartColumn != before.StartColumn || alert.EndColumn != before.EndColumn {
		alert.Ref, alert.CommitSHA = a.Ref, a.CommitSHA
		return true
	}
	return false
}
