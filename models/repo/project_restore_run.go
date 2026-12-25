// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
)

// The states of a project restore run.
const (
	ProjectRestoreRunning = "running"
	ProjectRestoreDone    = "done"
	ProjectRestoreFailed  = "failed"
)

// ProjectRestoreRun is a restore (or dry run) of a project snapshot started from the admin page or API, run in the
// background. Report holds the JSON of the restore's report as far as it got.
type ProjectRestoreRun struct {
	ID int64 `xorm:"pk autoincr"`
	// GroupID is the snapshot's project: at most one run of a project runs at a time
	GroupID     int64              `xorm:"INDEX NOT NULL"`
	SnapshotID  int64              `xorm:"NOT NULL DEFAULT 0"`
	NewProject  string             `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	DryRun      bool               `xorm:"NOT NULL DEFAULT false"`
	DoerID      int64              `xorm:"NOT NULL DEFAULT 0"`
	Status      string             `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	Report      string             `xorm:"LONGTEXT"`
	Error       string             `xorm:"LONGTEXT"`
	CreatedUnix timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	UpdatedUnix timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func init() {
	db.RegisterModel(new(ProjectRestoreRun))
}

// InsertProjectRestoreRun records a run that starts.
func InsertProjectRestoreRun(ctx context.Context, r *ProjectRestoreRun) error {
	r.Status, r.CreatedUnix, r.UpdatedUnix = ProjectRestoreRunning, timeutil.TimeStampNow(), timeutil.TimeStampNow()
	return db.Insert(ctx, r)
}

// UpdateProjectRestoreRun stores a run's status, report and error.
func UpdateProjectRestoreRun(ctx context.Context, r *ProjectRestoreRun) error {
	r.UpdatedUnix = timeutil.TimeStampNow()
	_, err := db.GetEngine(ctx).ID(r.ID).Cols("status", "report", "error", "updated_unix").Update(r)
	return err
}

// FailInterruptedProjectRestoreRuns marks the runs of a project still marked running as failed: called by the holder
// of the project's restore lock, so none of them runs any more (the instance that ran it stopped).
func FailInterruptedProjectRestoreRuns(ctx context.Context, groupID int64) error {
	_, err := db.GetEngine(ctx).Where("group_id = ? AND status = ?", groupID, ProjectRestoreRunning).Cols("status", "error", "updated_unix").
		Update(&ProjectRestoreRun{Status: ProjectRestoreFailed, Error: "interrupted", UpdatedUnix: timeutil.TimeStampNow()})
	return err
}

// FailProjectRestoreRun marks a run failed with a short error, leaving its report as it is.
func FailProjectRestoreRun(ctx context.Context, id int64, reason string) error {
	_, err := db.GetEngine(ctx).ID(id).Cols("status", "error", "updated_unix").
		Update(&ProjectRestoreRun{Status: ProjectRestoreFailed, Error: reason, UpdatedUnix: timeutil.TimeStampNow()})
	return err
}

// GetProjectRestoreRun returns a run of a project by ID.
func GetProjectRestoreRun(ctx context.Context, groupID, id int64) (*ProjectRestoreRun, error) {
	r := new(ProjectRestoreRun)
	if has, err := db.GetEngine(ctx).Where("id = ? AND group_id = ?", id, groupID).Get(r); err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("project restore run %d does not exist", id)
	}
	return r, nil
}

// FindProjectRestoreRuns returns the newest runs of a project, newest first.
func FindProjectRestoreRuns(ctx context.Context, groupID int64, limit int) ([]*ProjectRestoreRun, error) {
	var out []*ProjectRestoreRun
	return out, db.GetEngine(ctx).Where("group_id = ?", groupID).Desc("id").Limit(limit).Find(&out)
}
