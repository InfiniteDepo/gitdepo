// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"

	"xorm.io/builder"
)

// A code index set is a group of search pods holding a whole code index, with its own index state (the code
// status and branch rows with its name in index_set). With two sets (blue/green) a full rebuild goes into the one
// that isn't searched. The blue set's name is "", so an installation with one set has no row here and keeps its
// state where it always was.

// CodeIndexSet states. A set without a row is active if it is blue, idle if it is green.
const (
	CodeIndexSetIdle       = ""           // empty, not indexed into
	CodeIndexSetActive     = "active"     // searched, indexed into
	CodeIndexSetClearing   = "clearing"   // being emptied, not indexed into
	CodeIndexSetRebuilding = "rebuilding" // being rebuilt, indexed into, not searched
	CodeIndexSetStandby    = "standby"    // complete, indexed into, not searched: search can switch to it
)

// CodeIndexSet is the state of a code index set.
type CodeIndexSet struct {
	ID    int64  `xorm:"pk autoincr"`
	Name  string `xorm:"UNIQUE VARCHAR(32) NOT NULL"`
	State string `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	// Rebuild is what a clearing set becomes once emptied: rebuilding (true) or idle. QueuedThrough is the last
	// repository ID a rebuild has queued, -1 once it has queued them all.
	Rebuild       bool  `xorm:"NOT NULL DEFAULT false"`
	QueuedThrough int64 `xorm:"NOT NULL DEFAULT 0"`
	// Pods is the pod list the repositories were last queued for (JSON), Generations the start of each pod last
	// seen with an empty index (JSON, pod URL → generation), PodReports the pod lists the instances use (JSON,
	// list → first and last minute reported): a list is acted on once no instance reports another one.
	Pods        string             `xorm:"TEXT"`
	Generations string             `xorm:"TEXT"`
	PodReports  string             `xorm:"TEXT"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
}

func init() {
	db.RegisterModel(new(CodeIndexSet))
}

type codeIndexSetKey struct{}

// WithCodeIndexSet makes the code index state the functions of this package read and write with ctx that of set.
func WithCodeIndexSet(ctx context.Context, set string) context.Context {
	return context.WithValue(ctx, codeIndexSetKey{}, set)
}

// CodeIndexSetOf is the code index set of ctx: "" (blue) unless WithCodeIndexSet named another.
func CodeIndexSetOf(ctx context.Context) string {
	set, _ := ctx.Value(codeIndexSetKey{}).(string)
	return set
}

func indexSetOf(ctx context.Context, indexerType RepoIndexerType) string {
	if indexerType != RepoIndexerTypeCode {
		return ""
	}
	return CodeIndexSetOf(ctx)
}

// GetCodeIndexSet returns the state of set; one without a row has Name set and ID 0.
func GetCodeIndexSet(ctx context.Context, name string) (*CodeIndexSet, error) {
	set := &CodeIndexSet{}
	has, err := db.GetEngine(ctx).Where("name = ?", name).Get(set)
	if err != nil {
		return nil, err
	} else if !has {
		return &CodeIndexSet{Name: name, State: defaultCodeIndexSetState(name)}, nil
	}
	return set, nil
}

func defaultCodeIndexSetState(name string) string {
	if name == "" {
		return CodeIndexSetActive
	}
	return CodeIndexSetIdle
}

// ensureCodeIndexSet inserts set's row with its default state if it has none; a concurrent insert wins.
func ensureCodeIndexSet(ctx context.Context, name string) error {
	if has, err := db.GetEngine(ctx).Where("name = ?", name).Exist(new(CodeIndexSet)); err != nil || has {
		return err
	}
	if _, err := db.GetEngine(ctx).Insert(&CodeIndexSet{Name: name, State: defaultCodeIndexSetState(name)}); err != nil {
		if has, err2 := db.GetEngine(ctx).Where("name = ?", name).Exist(new(CodeIndexSet)); err2 != nil || !has {
			return err
		}
	}
	return nil
}

// SetCodeIndexSetState moves set from one of the states from to state; false if it was in none of them.
func SetCodeIndexSetState(ctx context.Context, name string, from []string, state string) (bool, error) {
	if err := ensureCodeIndexSet(ctx, name); err != nil {
		return false, err
	}
	n, err := db.GetEngine(ctx).Where(builder.Eq{"name": name}.And(builder.In("state", from))).Cols("state").
		Update(&CodeIndexSet{State: state})
	return n == 1, err
}

// SwitchCodeIndexSet makes set the searched one, if it is on standby or rebuilding with every repository queued,
// puts the set searched until now on standby and calls record in the same transaction; false if set was in
// neither state.
func SwitchCodeIndexSet(ctx context.Context, name string, others []string, record func(context.Context) error) (bool, error) {
	if err := ensureCodeIndexSet(ctx, name); err != nil {
		return false, err
	}
	for _, other := range others {
		if err := ensureCodeIndexSet(ctx, other); err != nil {
			return false, err
		}
	}
	switched := false
	err := db.WithTx(ctx, func(ctx context.Context) error {
		n, err := db.GetEngine(ctx).Where(builder.Eq{"name": name}.And(builder.Or(builder.Eq{"state": CodeIndexSetStandby},
			builder.Eq{"state": CodeIndexSetRebuilding, "queued_through": -1}))).
			Cols("state").Update(&CodeIndexSet{State: CodeIndexSetActive})
		if err != nil || n != 1 {
			return err
		}
		if _, err := db.GetEngine(ctx).Where(builder.Eq{"state": CodeIndexSetActive}.And(builder.In("name", others))).
			Cols("state").Update(&CodeIndexSet{State: CodeIndexSetStandby}); err != nil {
			return err
		}
		switched = true
		return record(ctx)
	})
	return switched && err == nil, err
}

// StartCodeIndexSetClear marks set as being emptied, then rebuilt or left idle, if it is neither active nor already
// being emptied, and calls record in the same transaction; false if it was in another state.
func StartCodeIndexSetClear(ctx context.Context, name string, rebuild bool, record func(context.Context) error) (bool, error) {
	if err := ensureCodeIndexSet(ctx, name); err != nil {
		return false, err
	}
	started := false
	err := db.WithTx(ctx, func(ctx context.Context) error {
		n, err := db.GetEngine(ctx).Where(builder.Eq{"name": name}.And(builder.In("state", CodeIndexSetIdle, CodeIndexSetRebuilding, CodeIndexSetStandby))).
			Cols("state", "rebuild", "queued_through").Update(&CodeIndexSet{State: CodeIndexSetClearing, Rebuild: rebuild})
		if err != nil || n != 1 {
			return err
		}
		started = true
		return record(ctx)
	})
	return started && err == nil, err
}

// SetCodeIndexSetQueued stores how far a rebuild of set has queued the repositories (-1: all of them); false if
// set is no longer rebuilding.
func SetCodeIndexSetQueued(ctx context.Context, name string, through int64) (bool, error) {
	n, err := db.GetEngine(ctx).Where(builder.Eq{"name": name, "state": CodeIndexSetRebuilding}).Cols("queued_through").
		Update(&CodeIndexSet{QueuedThrough: through})
	return n == 1, err
}

// SetCodeIndexSetPods stores the pod list queued for, the generations and the pod list reports of set.
func SetCodeIndexSetPods(ctx context.Context, name, pods, generations, reports string) error {
	if err := ensureCodeIndexSet(ctx, name); err != nil {
		return err
	}
	_, err := db.GetEngine(ctx).Where("name = ?", name).Cols("pods", "generations", "pod_reports").
		Update(&CodeIndexSet{Pods: pods, Generations: generations, PodReports: reports})
	return err
}

// DeleteCodeIndexSetRows forgets the whole index state of set: its code status and branch rows.
func DeleteCodeIndexSetRows(ctx context.Context, name string) error {
	if _, err := db.GetEngine(ctx).Where("index_set = ?", name).Delete(new(RepoIndexerBranch)); err != nil {
		return err
	}
	_, err := db.GetEngine(ctx).Where("index_set = ? AND indexer_type = ?", name, RepoIndexerTypeCode).Delete(new(RepoIndexerStatus))
	return err
}

// CountCodeIndexPending counts the repositories that match indexed (those the code indexer indexes), are not empty
// nor trashed, and have no status row of set at a commit: the ones a rebuild of set has still to index.
func CountCodeIndexPending(ctx context.Context, name string, indexed builder.Cond) (int64, error) {
	done := builder.Select("1").From("repo_indexer_status").Where(builder.Expr("`repo_indexer_status`.repo_id = `repository`.id").
		And(builder.Eq{"`repo_indexer_status`.indexer_type": RepoIndexerTypeCode, "`repo_indexer_status`.index_set": name}, builder.Neq{"`repo_indexer_status`.commit_sha": ""}))
	return db.GetEngine(ctx).Table("repository").Where(builder.Eq{"is_empty": false, "trashed_unix": 0}.
		And(indexed, builder.NotExists(done))).Count()
}
