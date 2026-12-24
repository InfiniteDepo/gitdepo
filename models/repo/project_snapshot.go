// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"
	"slices"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// ProjectSnapshotRepo is a repository a project snapshot holds, as it was when the snapshot was taken.
type ProjectSnapshotRepo struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Folder        string `json:"folder"`
	ObjectFormat  string `json:"object_format"`
	DefaultBranch string `json:"default_branch"`
}

// ProjectSnapshot is a snapshot gitdepo took of a project's share (an Azure Files share snapshot). Rows outlive the
// project: they are what restores it after a delete; retention deletes the snapshot and its row together.
type ProjectSnapshot struct {
	ID      int64  `xorm:"pk autoincr"`
	GroupID int64  `xorm:"INDEX NOT NULL"`
	OwnerID int64  `xorm:"NOT NULL DEFAULT 0"`
	Share   string `xorm:"VARCHAR(64) UNIQUE(snapshot) NOT NULL"`
	// SnapshotID is the provider's name of the snapshot.
	SnapshotID string                `xorm:"VARCHAR(64) UNIQUE(snapshot) NOT NULL"`
	Repos      []ProjectSnapshotRepo `xorm:"JSON TEXT"`
	// PurgedRepoIDs are the repositories a secret purge removed objects from after the snapshot was taken: the snapshot
	// still holds those objects, so a restore never brings these repositories back from it.
	PurgedRepoIDs []int64            `xorm:"JSON TEXT"`
	CreatedUnix   timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
}

func init() {
	db.RegisterModel(new(ProjectSnapshot))
}

// Repo returns the snapshot's entry of a repository, nil if it doesn't hold it.
func (s *ProjectSnapshot) Repo(repoID int64) *ProjectSnapshotRepo {
	for i := range s.Repos {
		if s.Repos[i].ID == repoID {
			return &s.Repos[i]
		}
	}
	return nil
}

// IsPurged reports whether a secret purge flagged the repository in this snapshot.
func (s *ProjectSnapshot) IsPurged(repoID int64) bool {
	return slices.Contains(s.PurgedRepoIDs, repoID)
}

// InsertProjectSnapshot records a snapshot that was taken.
func InsertProjectSnapshot(ctx context.Context, s *ProjectSnapshot) error {
	return db.Insert(ctx, s)
}

// GetProjectSnapshot returns a snapshot by ID.
func GetProjectSnapshot(ctx context.Context, id int64) (*ProjectSnapshot, error) {
	s := new(ProjectSnapshot)
	if has, err := db.GetEngine(ctx).ID(id).Get(s); err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("project snapshot %d does not exist", id)
	}
	return s, nil
}

// FindProjectSnapshots returns the snapshots of a project, newest first.
func FindProjectSnapshots(ctx context.Context, groupID int64) ([]*ProjectSnapshot, error) {
	var out []*ProjectSnapshot
	return out, db.GetEngine(ctx).Where("group_id = ?", groupID).Desc("created_unix", "id").Find(&out)
}

// FindProjectSnapshotsOfShare returns the snapshots taken of a share, oldest first.
func FindProjectSnapshotsOfShare(ctx context.Context, share string) ([]*ProjectSnapshot, error) {
	var out []*ProjectSnapshot
	return out, db.GetEngine(ctx).Where("share = ?", share).Asc("created_unix", "id").Find(&out)
}

// FindProjectSnapshotsBefore returns the snapshots taken before t, oldest first.
func FindProjectSnapshotsBefore(ctx context.Context, t timeutil.TimeStamp) ([]*ProjectSnapshot, error) {
	var out []*ProjectSnapshot
	return out, db.GetEngine(ctx).Where(builder.Lt{"created_unix": t}).Asc("created_unix", "id").Find(&out)
}

// LatestProjectSnapshot returns the newest snapshot of a project, nil if it has none.
func LatestProjectSnapshot(ctx context.Context, groupID int64) (*ProjectSnapshot, error) {
	s := new(ProjectSnapshot)
	if has, err := db.GetEngine(ctx).Where("group_id = ?", groupID).Desc("created_unix", "id").Get(s); err != nil || !has {
		return nil, err
	}
	return s, nil
}

// MarkProjectSnapshotPurged flags a repository in a snapshot after a secret purge of it.
func MarkProjectSnapshotPurged(ctx context.Context, id, repoID int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		// a no-op update locks the row first (SQLite has no SELECT ... FOR UPDATE)
		if _, err := db.GetEngine(ctx).Exec("UPDATE project_snapshot SET id = id WHERE id = ?", id); err != nil {
			return err
		}
		s := new(ProjectSnapshot)
		if has, err := db.GetEngine(ctx).ID(id).Get(s); err != nil || !has || s.IsPurged(repoID) {
			return err
		}
		s.PurgedRepoIDs = append(s.PurgedRepoIDs, repoID)
		_, err := db.GetEngine(ctx).ID(id).MustCols("purged_repo_ids").Update(s)
		return err
	})
}

// DeleteProjectSnapshot deletes a snapshot's row, once the snapshot is deleted.
func DeleteProjectSnapshot(ctx context.Context, id int64) error {
	_, err := db.GetEngine(ctx).ID(id).Delete(new(ProjectSnapshot))
	return err
}
