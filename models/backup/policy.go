// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package backup holds the backup policies, their runs and what each run wrote to its target (#26).
package backup

import (
	"context"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
)

// Policy is a scheduled backup of some repositories and of every repository of some organizations, now and later,
// to a storage profile ([backup.profile.<name>]) under Prefix, uploading new objects in Tier.
type Policy struct {
	ID       int64   `xorm:"pk autoincr"`
	Name     string  `xorm:"VARCHAR(64) UNIQUE NOT NULL"`
	RepoIDs  []int64 `xorm:"'repo_ids' JSON TEXT"`
	OrgIDs   []int64 `xorm:"'org_ids' JSON TEXT"`
	Schedule string  `xorm:"VARCHAR(255) NOT NULL"`
	Profile  string  `xorm:"VARCHAR(64) NOT NULL"`
	Prefix   string  `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	Tier     string  `xorm:"VARCHAR(32) NOT NULL DEFAULT ''"`
	// KeepRuns and KeepDays are the retention: the newest KeepRuns completed runs and the runs of the last KeepDays
	// days are kept (0 = that rule keeps none); the newest completed run is always kept.
	KeepRuns    int                `xorm:"NOT NULL DEFAULT 0"`
	KeepDays    int                `xorm:"NOT NULL DEFAULT 0"`
	Enabled     bool               `xorm:"NOT NULL DEFAULT true"`
	NextRunUnix timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
	CreatedUnix timeutil.TimeStamp `xorm:"created NOT NULL DEFAULT 0"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
}

func (Policy) TableName() string { return "backup_policy" }

func init() {
	db.RegisterModel(new(Policy))
	db.RegisterModel(new(Run))
	db.RegisterModel(new(RunRepo))
	db.RegisterModel(new(Object))
}

// GetPolicyByName returns a policy by its name.
func GetPolicyByName(ctx context.Context, name string) (*Policy, error) {
	p := new(Policy)
	if has, err := db.GetEngine(ctx).Where("name = ?", name).Get(p); err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("backup policy %q does not exist", name)
	}
	return p, nil
}

// GetPolicyByID returns a policy by its ID.
func GetPolicyByID(ctx context.Context, id int64) (*Policy, error) {
	p := new(Policy)
	if has, err := db.GetEngine(ctx).ID(id).Get(p); err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("backup policy %d does not exist", id)
	}
	return p, nil
}

// FindPolicies lists every policy by name.
func FindPolicies(ctx context.Context) ([]*Policy, error) {
	policies := make([]*Policy, 0, 8)
	return policies, db.GetEngine(ctx).Asc("name").Find(&policies)
}

// FindDuePolicies lists the enabled policies whose next run is at or before now.
func FindDuePolicies(ctx context.Context, now timeutil.TimeStamp) ([]*Policy, error) {
	policies := make([]*Policy, 0, 8)
	return policies, db.GetEngine(ctx).Where("enabled = ? AND next_run_unix <= ?", true, now).Asc("next_run_unix").Find(&policies)
}

// ClaimScheduledRun moves the next run of a policy from was to next, and reports whether this call did: with several
// instances only one starts the run of a tick.
func ClaimScheduledRun(ctx context.Context, id int64, was, next timeutil.TimeStamp) (bool, error) {
	n, err := db.GetEngine(ctx).Exec("UPDATE backup_policy SET next_run_unix = ? WHERE id = ? AND next_run_unix = ?", next, id, was)
	if err != nil {
		return false, err
	}
	affected, err := n.RowsAffected()
	return affected == 1, err
}

// DeletePolicy removes a policy with its runs and the rows of what it wrote; the objects in its target stay.
func DeletePolicy(ctx context.Context, id int64) error {
	for _, bean := range []any{new(Object), new(RunRepo), new(Run)} {
		if _, err := db.GetEngine(ctx).Where("policy_id = ?", id).Delete(bean); err != nil {
			return err
		}
	}
	_, err := db.DeleteByID[Policy](ctx, id)
	return err
}
