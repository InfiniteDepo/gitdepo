// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package backup

import (
	"context"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"

	"xorm.io/builder"
)

// Run statuses.
const (
	RunRunning   = "running"
	RunSucceeded = "succeeded"
	RunPartial   = "partial" // some repositories failed
	RunFailed    = "failed"
)

// RunError is a repository a run could not back up, with a reason code (the details are only logged).
type RunError struct {
	RepoID int64  `json:"repo_id,omitempty"`
	Reason string `json:"reason"`
}

// Run is one run of a policy. Catalog is the key of its catalog in the target, below the policy's prefix.
type Run struct {
	ID            int64              `xorm:"pk autoincr"`
	PolicyID      int64              `xorm:"INDEX NOT NULL"`
	TriggeredBy   string             `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	Status        string             `xorm:"VARCHAR(16) NOT NULL"`
	StartedUnix   timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	FinishedUnix  timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	ReposOK       int                `xorm:"'repos_ok' NOT NULL DEFAULT 0"`
	ReposFailed   int                `xorm:"NOT NULL DEFAULT 0"`
	ObjectsSent   int                `xorm:"NOT NULL DEFAULT 0"`
	BytesUploaded int64              `xorm:"NOT NULL DEFAULT 0"`
	Errors        []RunError         `xorm:"JSON TEXT"`
	Catalog       string             `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
}

func (Run) TableName() string { return "backup_run" }

// Done reports whether the run ended with a catalog that restores can read.
func (r *Run) Done() bool {
	return r.Status == RunSucceeded || r.Status == RunPartial
}

// RunRepo is the point a run backed up a repository at: a bundle and its chain (the full bundle's ID), with the refs
// of that point. Failed is set when this run could not back the repository up and carries the previous run's point,
// so the chain it needs stays. A row without a bundle (BundleID 0) is the claim of a run that is working on the
// chain: it is no point to restore, but it keeps the chain's objects like one.
type RunRepo struct {
	ID            int64             `xorm:"pk autoincr"`
	RunID         int64             `xorm:"INDEX NOT NULL"`
	PolicyID      int64             `xorm:"INDEX(chain) NOT NULL"`
	RepoID        int64             `xorm:"NOT NULL"`
	RepoName      string            `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	ChainID       int64             `xorm:"INDEX(chain) NOT NULL"`
	BundleID      int64             `xorm:"NOT NULL"`
	ObjectFormat  string            `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	DefaultBranch string            `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	Refs          map[string]string `xorm:"JSON TEXT"`
	Failed        bool              `xorm:"NOT NULL DEFAULT false"`
}

func (RunRepo) TableName() string { return "backup_run_repo" }

// Object is a bundle file a policy wrote to its target (ObjectKey, below the policy's prefix), with its checksum and the
// tier it was stored in.
type Object struct {
	ID          int64              `xorm:"pk autoincr"`
	PolicyID    int64              `xorm:"UNIQUE(bundle) INDEX(chain) NOT NULL"`
	RepoID      int64              `xorm:"NOT NULL"`
	RunID       int64              `xorm:"NOT NULL DEFAULT 0"` // the run that uploaded it
	ChainID     int64              `xorm:"INDEX(chain) NOT NULL"`
	BundleID    int64              `xorm:"UNIQUE(bundle) NOT NULL"`
	ObjectKey   string             `xorm:"VARCHAR(512) NOT NULL"`
	Checksum    string             `xorm:"VARCHAR(64) NOT NULL"`
	Size        int64              `xorm:"NOT NULL DEFAULT 0"`
	Tier        string             `xorm:"VARCHAR(32) NOT NULL DEFAULT ''"`
	CreatedUnix timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func (Object) TableName() string { return "backup_object" }

// InsertRun records a new run.
func InsertRun(ctx context.Context, r *Run) error {
	return db.Insert(ctx, r)
}

// UpdateRun stores a run's results.
func UpdateRun(ctx context.Context, r *Run) error {
	_, err := db.GetEngine(ctx).ID(r.ID).AllCols().Update(r)
	return err
}

// FindRuns lists the runs of a policy, newest first; limit 0 lists them all.
func FindRuns(ctx context.Context, policyID int64, limit int) ([]*Run, error) {
	runs := make([]*Run, 0, 8)
	sess := db.GetEngine(ctx).Where("policy_id = ?", policyID).Desc("id")
	if limit > 0 {
		sess = sess.Limit(limit)
	}
	return runs, sess.Find(&runs)
}

// InterruptRuns marks the runs of a policy still marked running as failed: called with the policy's lock held, they
// are left behind by an instance that stopped during the run.
func InterruptRuns(ctx context.Context, policyID int64, now timeutil.TimeStamp) error {
	_, err := db.GetEngine(ctx).Where("policy_id = ? AND status = ?", policyID, RunRunning).Cols("status", "finished_unix", "errors").
		Update(&Run{Status: RunFailed, FinishedUnix: now, Errors: []RunError{{Reason: "interrupted"}}})
	return err
}

// FindPoliciesWithRunningRuns lists the IDs of the policies with a run marked running.
func FindPoliciesWithRunningRuns(ctx context.Context) ([]int64, error) {
	ids := make([]int64, 0, 2)
	return ids, db.GetEngine(ctx).Table("backup_run").Where("status = ?", RunRunning).Distinct("policy_id").Find(&ids)
}

// InsertRunRepo records the point a run backed a repository up at, or its claim on a chain.
func InsertRunRepo(ctx context.Context, rr *RunRepo) error {
	return db.Insert(ctx, rr)
}

// UpdateRunRepo turns a run's claim on a chain into the point it backed the repository up at.
func UpdateRunRepo(ctx context.Context, rr *RunRepo) error {
	_, err := db.GetEngine(ctx).ID(rr.ID).AllCols().Update(rr)
	return err
}

// DeleteRunRepo removes a run's claim on a chain it could not back up.
func DeleteRunRepo(ctx context.Context, id int64) error {
	_, err := db.DeleteByID[RunRepo](ctx, id)
	return err
}

// GetLastRunRepos returns, per repository, the point of the policy's newest run that has one.
func GetLastRunRepos(ctx context.Context, policyID int64) (map[int64]*RunRepo, error) {
	newest := builder.Select("MAX(id)").From("backup_run_repo").
		Where(builder.Eq{"policy_id": policyID}.And(builder.Neq{"bundle_id": 0})).GroupBy("repo_id")
	repos := make([]*RunRepo, 0, 8)
	if err := db.GetEngine(ctx).Where(builder.In("id", newest)).Find(&repos); err != nil {
		return nil, err
	}
	last := make(map[int64]*RunRepo, len(repos))
	for _, rr := range repos {
		last[rr.RepoID] = rr
	}
	return last, nil
}

// HasObject reports whether a policy wrote a bundle to its target.
func HasObject(ctx context.Context, policyID, bundleID int64) (bool, error) {
	return db.GetEngine(ctx).Where("policy_id = ? AND bundle_id = ?", policyID, bundleID).Exist(new(Object))
}

// InsertObject records a bundle written to a policy's target.
func InsertObject(ctx context.Context, o *Object) error {
	return db.Insert(ctx, o)
}

// FindChainObjects lists the objects of a chain up to the bundle upTo, oldest first.
func FindChainObjects(ctx context.Context, policyID, chainID, upTo int64) ([]*Object, error) {
	objects := make([]*Object, 0, 8)
	return objects, db.GetEngine(ctx).Where("policy_id = ? AND chain_id = ? AND bundle_id <= ?", policyID, chainID, upTo).
		Asc("bundle_id").Find(&objects)
}

// DeleteRun removes a run and its repositories.
func DeleteRun(ctx context.Context, id int64) error {
	if _, err := db.GetEngine(ctx).Where("run_id = ?", id).Delete(new(RunRepo)); err != nil {
		return err
	}
	_, err := db.DeleteByID[Run](ctx, id)
	return err
}

// chainNeeded matches a run that needs (or claims) the chain of a backup_object row.
func chainNeeded() *builder.Builder {
	return builder.Select("1").From("backup_run_repo").Where(builder.Expr(
		"backup_run_repo.policy_id = backup_object.policy_id AND backup_run_repo.chain_id = backup_object.chain_id",
	))
}

// FindUnneededObjects lists the objects of a policy whose chain no run of the policy needs any more.
func FindUnneededObjects(ctx context.Context, policyID int64) ([]*Object, error) {
	objects := make([]*Object, 0, 8)
	return objects, db.GetEngine(ctx).Where(builder.Eq{"policy_id": policyID}.And(builder.NotExists(chainNeeded()))).
		Asc("id").Find(&objects)
}

// DeleteUnneededObject removes the row of an object unless a run needs its chain (again), in one statement: a run
// claims a chain before it looks for the chain's objects, so it either finds no row or keeps the object. It reports
// whether the row was removed; only then may the object be deleted from the target.
func DeleteUnneededObject(ctx context.Context, id int64) (bool, error) {
	n, err := db.GetEngine(ctx).Where(builder.Eq{"id": id}.And(builder.NotExists(chainNeeded()))).Delete(new(Object))
	return n == 1, err
}
