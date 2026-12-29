// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package codescan stores code scanning analyses (SARIF uploads) and the alerts they report.
//
// An alert is one finding of a tool in a repository, keyed by tool, rule ID and fingerprint. It has an instance per
// analysis key (tool, ref and category): an upload opens the instances it reports and fixes the open instances of its
// key it no longer reports. An alert is open while one of its instances is open, fixed once none is; a dismissal is
// kept until someone reopens it.
package codescan

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// The states of an alert; an instance is only open or fixed.
const (
	StateOpen      = "open"
	StateFixed     = "fixed"
	StateDismissed = "dismissed"
)

// States are the states of an alert, in the order the pages show them.
var States = []string{StateOpen, StateFixed, StateDismissed}

// DismissReasons are the reasons an alert can be dismissed with (GitHub's, as codes).
var DismissReasons = []string{"false_positive", "wont_fix", "used_in_tests"}

// The security severity levels (from a rule's numeric security-severity) and the SARIF levels.
var (
	SecuritySeverities = []string{"critical", "high", "medium", "low"}
	Levels             = []string{"error", "warning", "note", "none"}
)

// MaxCommentRunes is the longest dismissal comment.
const MaxCommentRunes = 280

// ErrAlertNotExist is an alert that is not in the repository.
var ErrAlertNotExist = util.NewNotExistErrorf("the code scanning alert does not exist")

// ErrAlertState is a change that the current state of the alert doesn't allow.
var ErrAlertState = errors.New("the code scanning alert can't change to this state")

// Analysis is one uploaded SARIF run, for one tool, ref and category.
type Analysis struct {
	ID           int64              `xorm:"pk autoincr"`
	RepoID       int64              `xorm:"INDEX(repo_key) NOT NULL"`
	AnalysisKey  string             `xorm:"VARCHAR(64) INDEX(repo_key) NOT NULL"`
	ToolName     string             `xorm:"VARCHAR(128) NOT NULL"`
	ToolVersion  string             `xorm:"VARCHAR(128) NOT NULL DEFAULT ''"`
	Ref          string             `xorm:"VARCHAR(255) NOT NULL"`
	Category     string             `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	CommitSHA    string             `xorm:"VARCHAR(64) NOT NULL"`
	ResultsCount int                `xorm:"NOT NULL DEFAULT 0"`
	UploaderID   int64              `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix  timeutil.TimeStamp `xorm:"created"`
}

func (*Analysis) TableName() string { return "code_scanning_analysis" }

// Alert is one finding (tool, rule and fingerprint) in a repository, with the place it was last reported at.
type Alert struct {
	ID               int64  `xorm:"pk autoincr"`
	RepoID           int64  `xorm:"UNIQUE(repo_finding) UNIQUE(repo_index) INDEX(repo_state) NOT NULL"`
	Index            int64  `xorm:"UNIQUE(repo_index) NOT NULL"`
	ToolName         string `xorm:"VARCHAR(128) UNIQUE(repo_finding) NOT NULL"`
	RuleID           string `xorm:"VARCHAR(255) UNIQUE(repo_finding) NOT NULL"`
	Fingerprint      string `xorm:"VARCHAR(64) UNIQUE(repo_finding) NOT NULL"`
	State            string `xorm:"VARCHAR(16) INDEX(repo_state) NOT NULL DEFAULT 'open'"`
	RuleName         string `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	RuleDescription  string `xorm:"TEXT"`
	Level            string `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	SecuritySeverity string `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	ToolVersion      string `xorm:"VARCHAR(128) NOT NULL DEFAULT ''"`
	// the place it was last reported at and the commit it was reported in; text from the upload, shown as plain text
	Message     string `xorm:"TEXT"`
	Path        string `xorm:"TEXT"`
	StartLine   int    `xorm:"NOT NULL DEFAULT 0"`
	EndLine     int    `xorm:"NOT NULL DEFAULT 0"`
	StartColumn int    `xorm:"NOT NULL DEFAULT 0"`
	EndColumn   int    `xorm:"NOT NULL DEFAULT 0"`
	Ref         string `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	CommitSHA   string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`

	FirstSeenCommit  string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	FixedCommit      string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	FixedUnix        timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	DismissedReason  string             `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	DismissedComment string             `xorm:"TEXT"`
	DismissedByID    int64              `xorm:"NOT NULL DEFAULT 0"`
	DismissedUnix    timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix      timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix      timeutil.TimeStamp `xorm:"updated"`
}

func (*Alert) TableName() string { return "code_scanning_alert" }

// Severity is what the pages and the filter show: the security severity, else the SARIF level.
func (a *Alert) Severity() string {
	if a.SecuritySeverity != "" {
		return a.SecuritySeverity
	}
	return a.Level
}

// Instance is an alert as one analysis key (tool, ref and category) reports it.
type Instance struct {
	ID          int64              `xorm:"pk autoincr"`
	AlertID     int64              `xorm:"UNIQUE(alert_key) NOT NULL"`
	RepoID      int64              `xorm:"INDEX(repo_key_state) NOT NULL"`
	AnalysisKey string             `xorm:"VARCHAR(64) UNIQUE(alert_key) INDEX(repo_key_state) NOT NULL"`
	Ref         string             `xorm:"VARCHAR(255) NOT NULL"`
	Category    string             `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	State       string             `xorm:"VARCHAR(16) INDEX(repo_key_state) NOT NULL DEFAULT 'open'"`
	FixedCommit string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated"`
}

func (*Instance) TableName() string { return "code_scanning_alert_instance" }

// CodeScanningAlertIndex is the per-repository alert number (group_id is the repository), like issue_index.
type CodeScanningAlertIndex db.ResourceIndex

func init() {
	db.RegisterModel(new(Analysis))
	db.RegisterModel(new(Alert))
	db.RegisterModel(new(Instance))
	db.RegisterModel(new(CodeScanningAlertIndex))
}

// AnalysisKey is the key of the analyses that replace each other: same tool, ref and category.
func AnalysisKey(tool, ref, category string) string {
	h := sha256.Sum256([]byte(tool + "\x00" + ref + "\x00" + category))
	return hex.EncodeToString(h[:])
}

// HasAnalyses tells whether anything was ever uploaded for the repository.
func HasAnalyses(ctx context.Context, repoID int64) (bool, error) {
	return db.GetEngine(ctx).Where("repo_id = ?", repoID).Exist(new(Analysis))
}

// GetAlert returns the alert with this number in the repository.
func GetAlert(ctx context.Context, repoID, index int64) (*Alert, error) {
	a := &Alert{}
	has, err := db.GetEngine(ctx).Where("repo_id = ? AND `index` = ?", repoID, index).Get(a)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, ErrAlertNotExist
	}
	return a, nil
}

// CountAlertsByState counts the alerts of a repository by state; with a ref, the alerts an analysis of that ref
// reported, by their state on that ref (one query per state).
func CountAlertsByState(ctx context.Context, repoID int64, ref string) (map[string]int64, error) {
	counts := make(map[string]int64, len(States))
	if ref != "" {
		for _, state := range States {
			n, err := db.Count[Alert](ctx, &AlertSearchOptions{RepoID: repoID, Ref: ref, State: state})
			if err != nil {
				return nil, err
			}
			counts[state] = n
		}
		return counts, nil
	}
	var rows []struct {
		State string
		N     int64
	}
	if err := db.GetEngine(ctx).Table("code_scanning_alert").Select("state, COUNT(*) AS n").Where("repo_id = ?", repoID).GroupBy("state").Find(&rows); err != nil {
		return nil, err
	}
	for _, r := range rows {
		counts[r.State] = r.N
	}
	return counts, nil
}

// SetRefState sets on alerts that are not dismissed their state on ref (open if an instance there is open, else
// fixed, with the commit and time of the instance fixed last), as AlertSearchOptions.Ref selects them (one query).
func SetRefState(ctx context.Context, alerts []*Alert, ref string) error {
	ids := make([]int64, 0, len(alerts))
	for _, a := range alerts {
		if a.State != StateDismissed {
			ids = append(ids, a.ID)
		}
	}
	if ref == "" || len(ids) == 0 {
		return nil
	}
	var instances []*Instance
	if err := db.GetEngine(ctx).In("alert_id", ids).And("ref = ?", ref).Find(&instances); err != nil {
		return err
	}
	byAlert := make(map[int64][]*Instance, len(instances))
	for _, in := range instances {
		byAlert[in.AlertID] = append(byAlert[in.AlertID], in)
	}
	for _, a := range alerts {
		ins := byAlert[a.ID]
		if a.State == StateDismissed || len(ins) == 0 {
			continue
		}
		// fixed since the latest of its instances was (the one written last, of several at the same time)
		last := slices.MaxFunc(ins, func(x, y *Instance) int {
			return cmp.Or(cmp.Compare(x.UpdatedUnix, y.UpdatedUnix), cmp.Compare(x.ID, y.ID))
		})
		a.State, a.FixedCommit, a.FixedUnix = StateFixed, last.FixedCommit, last.UpdatedUnix
		if slices.ContainsFunc(ins, func(in *Instance) bool { return in.State == StateOpen }) {
			a.State, a.FixedCommit, a.FixedUnix = StateOpen, "", 0
		}
	}
	return nil
}

// Tools are the tool names of the repository's alerts, for the filter.
func Tools(ctx context.Context, repoID int64) ([]string, error) {
	var tools []string
	return tools, db.GetEngine(ctx).Table("code_scanning_alert").Where("repo_id = ?", repoID).Distinct("tool_name").OrderBy("tool_name").Find(&tools)
}

// Refs are the refs analyses reported the repository's alerts on, for the filter (at most 100).
func Refs(ctx context.Context, repoID int64) ([]string, error) {
	var refs []string
	return refs, db.GetEngine(ctx).Table("code_scanning_alert_instance").Where("repo_id = ?", repoID).Distinct("ref").OrderBy("ref").Limit(100).Find(&refs)
}

// AlertSearchOptions selects the alerts of one repository, newest first.
type AlertSearchOptions struct {
	db.ListOptions
	RepoID   int64
	State    string // a state, or "" for every state
	ToolName string
	Severity string // a security severity or a SARIF level, as Alert.Severity
	Ref      string // only alerts with an instance on this ref, in their state on that ref (RefState)
}

// onRef is "the alert has an instance on ref", with the instance conditions given.
func onRef(ref string, conds ...builder.Cond) builder.Cond {
	return builder.Exists(builder.Select("1").From("code_scanning_alert_instance").Where(builder.And(append([]builder.Cond{
		builder.Expr("code_scanning_alert_instance.alert_id = code_scanning_alert.id"), builder.Eq{"code_scanning_alert_instance.ref": ref},
	}, conds...)...)))
}

func (o *AlertSearchOptions) ToConds() builder.Cond {
	cond := builder.NewCond().And(builder.Eq{"repo_id": o.RepoID})
	openOnRef := onRef(o.Ref, builder.Eq{"code_scanning_alert_instance.state": StateOpen})
	switch {
	case o.State == "":
	case o.Ref == "" || o.State == StateDismissed: // a dismissal is of the alert, on every ref
		cond = cond.And(builder.Eq{"state": o.State})
	case o.State == StateOpen:
		cond = cond.And(builder.Neq{"state": StateDismissed}, openOnRef)
	default: // fixed on the ref: reported there, open there no more
		cond = cond.And(builder.Neq{"state": StateDismissed}, builder.Not{openOnRef})
	}
	if o.ToolName != "" {
		cond = cond.And(builder.Eq{"tool_name": o.ToolName})
	}
	switch {
	case o.Severity == "":
	case slices.Contains(SecuritySeverities, o.Severity):
		cond = cond.And(builder.Eq{"security_severity": o.Severity})
	default:
		cond = cond.And(builder.Eq{"security_severity": "", "level": o.Severity})
	}
	if o.Ref != "" {
		cond = cond.And(onRef(o.Ref))
	}
	return cond
}

func (o *AlertSearchOptions) ToOrders() string { return "`index` DESC" }

// GetInstances returns the instances of an alert, by ref.
func GetInstances(ctx context.Context, alertID int64) ([]*Instance, error) {
	var instances []*Instance
	return instances, db.GetEngine(ctx).Where("alert_id = ?", alertID).OrderBy("ref, category").Find(&instances)
}

// DismissAlert dismisses an open or fixed alert (a dismissed one gets the new reason). It returns the alert as it was.
func DismissAlert(ctx context.Context, repoID, index int64, reason, comment string, doerID int64) (*Alert, error) {
	before, err := GetAlert(ctx, repoID, index)
	if err != nil {
		return nil, err
	}
	n, err := db.GetEngine(ctx).Where("id = ? AND state = ?", before.ID, before.State).Cols("state", "dismissed_reason", "dismissed_comment", "dismissed_by_id", "dismissed_unix").
		Update(&Alert{State: StateDismissed, DismissedReason: reason, DismissedComment: comment, DismissedByID: doerID, DismissedUnix: timeutil.TimeStampNow()})
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, ErrAlertState
	}
	return before, nil
}

// ReopenAlert reopens a dismissed alert: open if an instance is open, else fixed. It returns the alert as it was.
func ReopenAlert(ctx context.Context, repoID, index int64) (*Alert, error) {
	before, err := GetAlert(ctx, repoID, index)
	if err != nil {
		return nil, err
	}
	if before.State != StateDismissed {
		return nil, ErrAlertState
	}
	open, err := db.GetEngine(ctx).Where("alert_id = ? AND state = ?", before.ID, StateOpen).Exist(new(Instance))
	if err != nil {
		return nil, err
	}
	state := StateFixed
	if open {
		state = StateOpen
	}
	n, err := db.GetEngine(ctx).Where("id = ? AND state = ?", before.ID, StateDismissed).Cols("state", "dismissed_reason", "dismissed_comment", "dismissed_by_id", "dismissed_unix").
		Update(&Alert{State: state})
	if err != nil {
		return nil, err
	}
	if n != 1 {
		return nil, ErrAlertState
	}
	return before, nil
}
