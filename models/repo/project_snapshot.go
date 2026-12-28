// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"
	"fmt"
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
	PurgedRepoIDs []int64 `xorm:"'purged_repo_ids' JSON TEXT"`
	// RestoredGroupIDs are the projects restores of this snapshot created: a run refused while the new project's share
	// was prepared may go on in its (empty) project, never in another one.
	RestoredGroupIDs []int64 `xorm:"'restored_group_ids' JSON TEXT"`
	// WritesPaused is a snapshot taken while every repository on the share was held still (their write locks held
	// exclusively), so they are at one consistent point; else it is crash-consistent.
	WritesPaused bool `xorm:"NOT NULL DEFAULT false"`
	// CreatedUnix is when gitdepo started to take the snapshot.
	CreatedUnix timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
}

// ProjectSnapshotLineage is a repository a project restore created from a snapshot's copy of another repository, so
// a secret purge of it also flags the snapshots that hold its source.
type ProjectSnapshotLineage struct {
	RepoID       int64 `xorm:"pk"`
	SourceRepoID int64 `xorm:"INDEX NOT NULL"`
	SnapshotID   int64 `xorm:"NOT NULL DEFAULT 0"`
}

// ProjectSnapshotPurge is when the last real secret purge of a repository ended: a snapshot started before then may
// hold the purged objects, flagged or not.
type ProjectSnapshotPurge struct {
	RepoID     int64              `xorm:"pk"`
	PurgedUnix timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func init() {
	db.RegisterModel(new(ProjectSnapshot))
	db.RegisterModel(new(ProjectSnapshotLineage))
	db.RegisterModel(new(ProjectSnapshotPurge))
}

// maxLineage bounds the walk of restore lineage (a chain of restores of restores).
const maxLineage = 100

// InsertProjectSnapshotLineage records that a restore created repoID from the copy of sourceRepoID in a snapshot.
func InsertProjectSnapshotLineage(ctx context.Context, repoID, sourceRepoID, snapshotID int64) error {
	return db.Insert(ctx, &ProjectSnapshotLineage{RepoID: repoID, SourceRepoID: sourceRepoID, SnapshotID: snapshotID})
}

// ProjectSnapshotSources returns repoID and the repositories it was restored from, nearest first.
func ProjectSnapshotSources(ctx context.Context, repoID int64) ([]int64, error) {
	ids := []int64{repoID}
	for len(ids) < maxLineage {
		l := new(ProjectSnapshotLineage)
		if has, err := db.GetEngine(ctx).ID(ids[len(ids)-1]).Get(l); err != nil {
			return nil, err
		} else if !has || slices.Contains(ids, l.SourceRepoID) {
			break
		}
		ids = append(ids, l.SourceRepoID)
	}
	if len(ids) >= maxLineage {
		return nil, fmt.Errorf("repository %d: restore lineage longer than %d", repoID, maxLineage)
	}
	return ids, nil
}

// ProjectSnapshotDescendants returns repoID and the repositories restored from it, from those, and so on.
func ProjectSnapshotDescendants(ctx context.Context, repoID int64) ([]int64, error) {
	ids := []int64{repoID}
	for i := 0; i < len(ids); i++ {
		if len(ids) >= maxLineage {
			return nil, fmt.Errorf("repository %d: more than %d restored from it", repoID, maxLineage)
		}
		var next []int64
		if err := db.GetEngine(ctx).Table("project_snapshot_lineage").Where("source_repo_id = ?", ids[i]).Cols("repo_id").Find(&next); err != nil {
			return nil, err
		}
		for _, id := range next {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids, nil
}

// RecordProjectSnapshotPurge records the end of a real secret purge of a repository.
func RecordProjectSnapshotPurge(ctx context.Context, repoID int64, t timeutil.TimeStamp) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if n, err := db.GetEngine(ctx).ID(repoID).Cols("purged_unix").Update(&ProjectSnapshotPurge{PurgedUnix: t}); err != nil || n > 0 {
			return err
		}
		return db.Insert(ctx, &ProjectSnapshotPurge{RepoID: repoID, PurgedUnix: t})
	})
}

// PurgedSince reports whether a real secret purge of one of the repositories ended at or after t.
func PurgedSince(ctx context.Context, repoIDs []int64, t timeutil.TimeStamp) (bool, error) {
	return db.GetEngine(ctx).Where(builder.In("repo_id", repoIDs).And(builder.Gte{"purged_unix": t})).Exist(new(ProjectSnapshotPurge))
}

// AddProjectSnapshotRestoredGroup records a project a restore of the snapshot created.
func AddProjectSnapshotRestoredGroup(ctx context.Context, id, groupID int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := db.GetEngine(ctx).Exec("UPDATE project_snapshot SET id = id WHERE id = ?", id); err != nil {
			return err
		}
		s, err := GetProjectSnapshot(ctx, id)
		if err != nil {
			return err
		}
		s.RestoredGroupIDs = append(s.RestoredGroupIDs, groupID)
		_, err = db.GetEngine(ctx).ID(id).MustCols("restored_group_ids").Update(s)
		return err
	})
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

// ProjectSnapshotCount is how many snapshots a project has, and when its newest was taken.
type ProjectSnapshotCount struct {
	GroupID int64
	Count   int64
	Latest  timeutil.TimeStamp
}

// CountProjectSnapshotsByProject returns the projects that have snapshots, the most recently snapshotted first.
func CountProjectSnapshotsByProject(ctx context.Context) ([]*ProjectSnapshotCount, error) {
	var out []*ProjectSnapshotCount
	return out, db.GetEngine(ctx).Table("project_snapshot").Select("group_id, COUNT(*) AS count, MAX(created_unix) AS latest").
		GroupBy("group_id").OrderBy("latest DESC, group_id").Find(&out)
}
