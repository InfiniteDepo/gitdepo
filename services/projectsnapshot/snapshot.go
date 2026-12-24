// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package projectsnapshot takes, keeps and restores snapshots of project shares (Azure Files share snapshots through
// the storage provider). A provider without snapshots (local volumes, EFS) has none: its projects are backed up by
// their repositories' bundles (services/repobundle). See docs/backups.md.
package projectsnapshot

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/log"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
)

// ErrNoSnapshots is the answer of a storage provider that takes no snapshots.
var ErrNoSnapshots = util.NewInvalidArgumentErrorf("this storage provider takes no snapshots: restore the project's repositories from their bundles ([backups])")

// ErrNoRepos is a project with no repository on its share: there is nothing to snapshot.
var ErrNoRepos = util.NewInvalidArgumentErrorf("the project has no repository on its share")

// ErrReadOnly refuses a change of snapshots in read-only maintenance mode.
var ErrReadOnly = util.NewPermissionDeniedErrorf("the instance is in maintenance mode")

// LockShare holds the snapshots of a share: Take holds it while a snapshot is taken and recorded, the secret purge
// while it lists and flags them, so no snapshot is taken unseen by a purge that runs meanwhile.
func LockShare(ctx context.Context, share string) (context.Context, globallock.ReleaseFunc, error) {
	return globallock.Lock(ctx, "project_snapshot_share_"+share)
}

// shareRepos returns the repositories of the project that live on share, trashed ones too.
func shareRepos(ctx context.Context, groupID int64, share string) ([]*repo_model.Repository, error) {
	var repos []*repo_model.Repository
	return repos, db.GetEngine(ctx).Where("group_id = ? AND storage_share = ?", groupID, share).Asc("id").Find(&repos)
}

// Take takes a snapshot of the project's share and records it, with the repositories it holds. The snapshot is
// crash-consistent: pushes go on while it is taken, and git writes objects before the refs that name them.
func Take(ctx context.Context, group *repo_model.RepoGroup, reason string) (*repo_model.ProjectSnapshot, error) {
	if setting.GetMaintenance(ctx).ReadOnly() {
		return nil, ErrReadOnly
	}
	snapshotter := repostorage.GetSnapshotter()
	if snapshotter == nil {
		return nil, ErrNoSnapshots
	}
	ok, held, release, err := globallock.TryLock(ctx, fmt.Sprintf("project_snapshot_%d", group.ID))
	if err != nil {
		return nil, err
	} else if !ok {
		return nil, util.NewAlreadyExistErrorf("a snapshot of project %d is being taken", group.ID)
	}
	defer release()
	ctx = held

	share := group.StorageShare()
	held, releaseShare, err := LockShare(ctx, share)
	if err != nil {
		return nil, err
	}
	defer releaseShare()
	ctx = held
	repos, err := shareRepos(ctx, group.ID, share)
	if err != nil {
		return nil, err
	}
	if len(repos) == 0 {
		return nil, ErrNoRepos
	}
	// Azure keeps at most 200 per share; the cap leaves room for the operator's own
	if existing, err := snapshotter.ListSnapshots(ctx, share); err != nil {
		return nil, err
	} else if len(existing) >= setting.MaxProjectSnapshots {
		return nil, util.NewInvalidArgumentErrorf("share %s has %d snapshots, gitdepo takes none past %d: delete some first", share, len(existing), setting.MaxProjectSnapshots)
	}
	// the clock retention counts with, read before the snapshot: a purge that ended later may not be in it
	started := timeutil.TimeStampNow()
	snap, err := snapshotter.CreateSnapshot(ctx, share)
	if err != nil {
		return nil, err
	}
	row := &repo_model.ProjectSnapshot{
		GroupID: group.ID, OwnerID: group.OwnerID, Share: share, SnapshotID: snap.ID, CreatedUnix: started,
	}
	for _, r := range repos {
		row.Repos = append(row.Repos, repo_model.ProjectSnapshotRepo{
			ID: r.ID, Name: r.Name, Folder: r.StorageFolder, ObjectFormat: r.ObjectFormatName, DefaultBranch: r.DefaultBranch,
		})
	}
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := repo_model.InsertProjectSnapshot(ctx, row); err != nil {
			return err
		}
		return repo_model.RecordProject(ctx, "org.project.snapshot_created", group, map[string]any{
			"snapshot_id": row.ID, "snapshot": snap.ID, "share": share, "reason": reason, "counts": map[string]any{"repos": len(row.Repos)},
		})
	}); err != nil {
		// an unrecorded snapshot would never expire: take it back
		if delErr := snapshotter.DeleteSnapshot(context.WithoutCancel(ctx), share, snap.ID); delErr != nil {
			log.Error("Delete the unrecorded snapshot %s of share %s: %v", snap.ID, share, delErr)
		}
		return nil, err
	}
	return row, nil
}

// Delete deletes a snapshot gitdepo took, and then its row, recorded with reason (retention, purge, manual).
func Delete(ctx context.Context, s *repo_model.ProjectSnapshot, reason string) error {
	if setting.GetMaintenance(ctx).ReadOnly() {
		return ErrReadOnly
	}
	snapshotter := repostorage.GetSnapshotter()
	if snapshotter == nil {
		return ErrNoSnapshots
	}
	if err := snapshotter.DeleteSnapshot(ctx, s.Share, s.SnapshotID); err != nil {
		return err
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := repo_model.DeleteProjectSnapshot(ctx, s.ID); err != nil {
			return err
		}
		return audit_model.Record(ctx, audit_model.Event{
			Action: "org.project.snapshot_deleted", Result: audit_model.ResultSuccess, OwnerID: s.OwnerID, GroupID: s.GroupID,
			TargetType: "project", TargetID: s.GroupID,
			Data: map[string]any{"snapshot_id": s.ID, "snapshot": s.SnapshotID, "share": s.Share, "reason": reason},
		})
	})
}

// Run is the cron task project_snapshots: a snapshot of every project whose last one is PROJECT_SNAPSHOT_INTERVAL
// old, then the retention. It does nothing unless [backups] PROJECT_SNAPSHOTS is on with a provider that takes
// snapshots.
func Run(ctx context.Context) error {
	if !setting.Backups.ProjectSnapshots || repostorage.GetSnapshotter() == nil {
		return nil
	}
	if setting.GetMaintenance(ctx).ReadOnly() {
		log.Info("Project snapshots: skipped in maintenance mode")
		return nil
	}
	ctx = audit_model.WithSystem(ctx, "project_snapshots")
	var groups []*repo_model.RepoGroup
	if err := db.GetEngine(ctx).Asc("id").Find(&groups); err != nil {
		return err
	}
	now := timeutil.TimeStampNow()
	due := now.Add(-int64(setting.Backups.ProjectSnapshotInterval/time.Second) + 60) // a run a minute early is on time
	var errs []error
	for _, group := range groups {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		latest, err := repo_model.LatestProjectSnapshot(ctx, group.ID)
		if err != nil {
			return err
		}
		if latest != nil && latest.CreatedUnix > due {
			continue
		}
		if _, err := Take(ctx, group, "schedule"); err != nil && !errors.Is(err, ErrNoRepos) && !errors.Is(err, util.ErrAlreadyExist) {
			log.Error("Snapshot of project %d: %v", group.ID, err)
			errs = append(errs, fmt.Errorf("project %d: %w", group.ID, err))
		}
	}
	if err := Expire(ctx, now); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Expire deletes the snapshots older than PROJECT_SNAPSHOT_RETENTION_DAYS, but the newest of each live project.
func Expire(ctx context.Context, now timeutil.TimeStamp) error {
	old, err := repo_model.FindProjectSnapshotsBefore(ctx, now.Add(-int64(setting.Backups.ProjectSnapshotRetentionDays)*24*3600))
	if err != nil {
		return err
	}
	var errs []error
	for _, s := range old {
		latest, err := repo_model.LatestProjectSnapshot(ctx, s.GroupID)
		if err != nil {
			return err
		}
		if latest.ID == s.ID {
			if _, err := repo_model.GetRepoGroupByIDAnyOwner(ctx, s.GroupID); err == nil {
				continue // the newest recovery point of a live project
			} else if !errors.Is(err, repo_model.ErrRepoGroupNotExist) {
				return err
			}
		}
		if err := Delete(ctx, s, "retention"); err != nil {
			log.Error("Delete snapshot %d (%s of share %s): %v", s.ID, s.SnapshotID, s.Share, err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Held is a snapshot that may hold a repository's objects, for the secret purge.
type Held struct {
	ID      string
	Created time.Time
	// Row is the snapshot's row; nil for a snapshot of the share gitdepo didn't take.
	Row *repo_model.ProjectSnapshot
	// RepoIDs are the entries of Row that hold the repository: itself, or a repository it was restored from.
	RepoIDs []int64
}

// HoldingRepo returns the snapshots that hold the repository or one it was restored from: the ones gitdepo took (of
// any share they were on), and the share's snapshots gitdepo didn't take.
func HoldingRepo(ctx context.Context, repo *repo_model.Repository) ([]Held, error) {
	ids, err := repo_model.ProjectSnapshotSources(ctx, repo.ID)
	if err != nil {
		return nil, err
	}
	var out []Held
	byRow := map[int64]int{}
	known := map[string]bool{}
	for _, id := range ids {
		var rows []*repo_model.ProjectSnapshot
		// the JSON is written by Go's encoder, so an entry starts with {"id":<id>,
		if err := db.GetEngine(ctx).Where("repos LIKE ?", fmt.Sprintf(`%%{"id":%d,%%`, id)).Asc("created_unix", "id").Find(&rows); err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r.Repo(id) == nil {
				continue
			}
			if i, ok := byRow[r.ID]; ok {
				out[i].RepoIDs = append(out[i].RepoIDs, id)
				continue
			}
			byRow[r.ID] = len(out)
			out = append(out, Held{ID: r.SnapshotID, Created: r.CreatedUnix.AsTime(), Row: r, RepoIDs: []int64{id}})
			known[r.Share+"/"+r.SnapshotID] = true
		}
	}
	snapshotter := repostorage.GetSnapshotter()
	if snapshotter != nil && repo.StorageShare != repostorage.LegacyShare {
		others, err := snapshotter.ListSnapshots(ctx, repo.StorageShare)
		if err != nil {
			return out, err
		}
		for _, o := range others {
			if !known[repo.StorageShare+"/"+o.ID] {
				out = append(out, Held{ID: o.ID, Created: o.Created})
			}
		}
	}
	slices.SortStableFunc(out, func(a, b Held) int { return a.Created.Compare(b.Created) })
	return out, nil
}
