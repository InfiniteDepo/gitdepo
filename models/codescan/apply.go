// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package codescan

import (
	"context"
	"fmt"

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

const (
	chunk       = 500 // IDs in one IN list
	insertChunk = 100 // rows in one insert, under every database's limit of bound values
)

// ApplyAnalysis stores an analysis and updates the alerts of its tool: every finding opens its alert and its
// instance of the analysis key; every open instance of the key that the analysis doesn't report is fixed in its
// commit, and so is an alert left without an open instance. Findings with the same rule and fingerprint are one
// alert (the first one's place is kept). Call it in a transaction, with the repository's uploads serialized.
func ApplyAnalysis(ctx context.Context, a *Analysis, findings []*Finding) (*ApplyResult, error) {
	e := db.GetEngine(ctx)
	if _, err := e.Insert(a); err != nil {
		return nil, err
	}
	// only the latest analysis of a key is kept
	if _, err := e.Where("repo_id = ? AND analysis_key = ? AND id < ?", a.RepoID, a.AnalysisKey, a.ID).Delete(new(Analysis)); err != nil {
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
	var created []*Alert
	var reopen, toOpen []int64 // fixed alerts reported again; instances of the key reported again
	newInstances := make([]*Instance, 0, len(order))
	for _, k := range order {
		f := byKey[k]
		alert := alerts[k]
		if alert == nil {
			alert = &Alert{RepoID: a.RepoID, ToolName: a.ToolName, RuleID: f.RuleID, Fingerprint: f.Fingerprint, State: StateOpen, FirstSeenCommit: a.CommitSHA}
			setPlace(alert, a, f)
			alert.Ref, alert.CommitSHA = a.Ref, a.CommitSHA
			created = append(created, alert)
			continue
		}
		if setPlace(alert, a, f) {
			if _, err := e.ID(alert.ID).Cols("rule_name", "rule_description", "level", "security_severity", "tool_version", "message", "path", "start_line", "end_line", "start_column", "end_column", "ref", "commit_sha").
				Update(alert); err != nil {
				return nil, err
			}
		}
		if alert.State == StateFixed {
			reopen = append(reopen, alert.ID)
		}
		seen.Add(alert.ID)
		switch in := instances[alert.ID]; {
		case in == nil:
			newInstances = append(newInstances, &Instance{AlertID: alert.ID, RepoID: a.RepoID, AnalysisKey: a.AnalysisKey, Ref: a.Ref, Category: a.Category, State: StateOpen})
		case in.State != StateOpen:
			toOpen = append(toOpen, in.ID)
		}
	}

	if len(created) > 0 {
		// numbers are reserved at once: the first through the index row, the rest with one update of it
		first, err := db.GetNextResourceIndex(ctx, "code_scanning_alert_index", a.RepoID)
		if err != nil {
			return nil, err
		}
		if _, err := e.Exec("UPDATE code_scanning_alert_index SET max_index = max_index + ? WHERE group_id = ?", len(created)-1, a.RepoID); err != nil {
			return nil, err
		}
		for i, alert := range created {
			alert.Index = first + int64(i)
		}
		for i := 0; i < len(created); i += insertChunk {
			if _, err := e.Insert(created[i:min(i+insertChunk, len(created))]); err != nil {
				return nil, err
			}
		}
		// the IDs, by number (a multi-row insert doesn't set them on every database)
		var ids []struct {
			ID    int64
			Index int64
		}
		if err := e.Table("code_scanning_alert").Cols("id", "`index`").Where("repo_id = ? AND `index` >= ? AND `index` < ?", a.RepoID, first, first+int64(len(created))).Find(&ids); err != nil {
			return nil, err
		}
		if len(ids) != len(created) {
			return nil, fmt.Errorf("code scanning: %d of %d new alerts read back", len(ids), len(created))
		}
		for _, r := range ids {
			created[r.Index-first].ID = r.ID
		}
		for _, alert := range created {
			seen.Add(alert.ID)
			newInstances = append(newInstances, &Instance{AlertID: alert.ID, RepoID: a.RepoID, AnalysisKey: a.AnalysisKey, Ref: a.Ref, Category: a.Category, State: StateOpen})
		}
		res.New = len(created)
	}
	for i := 0; i < len(newInstances); i += insertChunk {
		if _, err := e.Insert(newInstances[i:min(i+insertChunk, len(newInstances))]); err != nil {
			return nil, err
		}
	}
	for i := 0; i < len(toOpen); i += chunk {
		if _, err := e.In("id", toOpen[i:min(i+chunk, len(toOpen))]).Cols("state", "fixed_commit").Update(&Instance{State: StateOpen}); err != nil {
			return nil, err
		}
	}
	for i := 0; i < len(reopen); i += chunk {
		// only alerts still fixed: a dismissal made meanwhile stays
		n, err := e.In("id", reopen[i:min(i+chunk, len(reopen))]).And("state = ?", StateFixed).Cols("state", "fixed_commit", "fixed_unix").
			Update(&Alert{State: StateOpen})
		if err != nil {
			return nil, err
		}
		res.Reopened += int(n)
	}
	// a dismissed alert reported again is no longer fixed anywhere
	seenIDs := seen.Values()
	for i := 0; i < len(seenIDs); i += chunk {
		if _, err := e.In("id", seenIDs[i:min(i+chunk, len(seenIDs))]).And("state = ? AND fixed_commit <> ''", StateDismissed).Cols("fixed_commit", "fixed_unix").
			NoAutoTime().Update(&Alert{}); err != nil {
			return nil, err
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
