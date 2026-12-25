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
	"sync"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/log"
	repo_module "forgejo.org/modules/repository"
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

// Take takes a crash-consistent snapshot of the project's share and records it, with the repositories it holds:
// pushes go on while it is taken, and git writes objects before the refs that name them.
func Take(ctx context.Context, group *repo_model.RepoGroup, reason string) (*repo_model.ProjectSnapshot, error) {
	return TakeWith(ctx, group, TakeOptions{Reason: reason})
}

// TakeOptions are how a snapshot is taken.
type TakeOptions struct {
	Reason string
	// PauseWrites is how long to wait for the write locks of every repository on the share, taken exclusively, so the
	// snapshot holds them at one consistent point; 0 takes a crash-consistent snapshot.
	PauseWrites time.Duration
	// RequirePause refuses the snapshot (ErrWritesBusy) when the writes can't be paused in time; else a
	// crash-consistent one is taken and recorded as such.
	RequirePause bool
}

// ManualWritePause is how long `project-snapshot take --pause-writes` waits for the writes to pause:
// PROJECT_SNAPSHOT_WRITE_PAUSE, or 5s when the schedule doesn't pause.
func ManualWritePause() time.Duration {
	if setting.Backups.ProjectSnapshotWritePause > 0 {
		return setting.Backups.ProjectSnapshotWritePause
	}
	return 5 * time.Second
}

// ErrWritesBusy refuses a snapshot that must pause writes when a repository kept changing past the wait.
var ErrWritesBusy = util.NewAlreadyExistErrorf("the project's repositories are being changed: the writes couldn't be paused in time, try again later")

// Take outcomes of a pause, recorded as the audit entry's pause.
const (
	pauseOff     = "off"
	pausePaused  = "paused"
	pauseBusy    = "busy"    // the writes couldn't be paused (the locks weren't all taken in time, or an error)
	pauseExpired = "expired" // the snapshot call outlasted PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD, or a lock was lost
)

// pauseWrites holds the write locks of repos (ascending IDs) exclusively, waiting at most wait for all of them: pushes
// and other changes wait meanwhile, and are refused with repo_model.ErrSwitchingStorage after
// [repository] STORAGE_MOVE_LOCK_TIMEOUT like during a storage switch. The hold ends by itself maxHold after the
// first lock was taken, so no repository is paused for longer than wait + maxHold. held is done once any lock is
// released or lost. release, safe to call more than once, reports whether the hold was still whole: no lock released
// by the timer before it. It returns repo_module.ErrWriteBusy, holding nothing, when the locks weren't all taken in
// time (or not before the hold would have ended).
func pauseWrites(ctx context.Context, repos []*repo_model.Repository, wait, maxHold time.Duration) (held context.Context, release func() bool, err error) {
	var releases []func()
	var once sync.Once
	releaseAll := func() {
		once.Do(func() {
			for _, rel := range slices.Backward(releases) {
				rel()
			}
		})
	}
	deadline := time.Now().Add(wait)
	var holdEnd time.Time
	held = ctx
	for _, r := range repos {
		next, rel, err := repo_module.LockWriteExclusiveWithin(held, r.ID, time.Until(deadline))
		if err != nil {
			releaseAll()
			return nil, nil, err
		}
		if holdEnd.IsZero() {
			holdEnd = time.Now().Add(maxHold)
		}
		held = next
		releases = append(releases, rel)
	}
	rest := time.Until(holdEnd)
	if rest <= 0 {
		releaseAll()
		return nil, nil, repo_module.ErrWriteBusy
	}
	timer := time.AfterFunc(rest, releaseAll)
	return held, func() bool {
		whole := timer.Stop()
		releaseAll()
		return whole
	}, nil
}

// pause takes the write locks of every repository on the share and reads the repositories again under them: a
// repository moved onto or off the share meanwhile means the locks are taken again, once. It returns the
// repositories as read under the locks.
func pause(ctx context.Context, group *repo_model.RepoGroup, share string, repos []*repo_model.Repository, wait time.Duration) ([]*repo_model.Repository, context.Context, func() bool, error) {
	maxHold := setting.Backups.ProjectSnapshotWritePauseMaxHold
	// a writer waits at most STORAGE_MOVE_LOCK_TIMEOUT before it is refused; a pause that long refuses pushes
	if wait+maxHold >= setting.RepoStorage.MoveLockTimeout {
		return nil, nil, nil, fmt.Errorf("a write pause of %v plus a hold of %v is not shorter than [repository] STORAGE_MOVE_LOCK_TIMEOUT (%v)", wait, maxHold, setting.RepoStorage.MoveLockTimeout)
	}
	for range 2 {
		held, release, err := pauseWrites(ctx, repos, wait, maxHold)
		if err != nil {
			return nil, nil, nil, err
		}
		now, err := shareRepos(ctx, group.ID, share)
		if err != nil {
			release()
			return nil, nil, nil, err
		}
		if slices.EqualFunc(now, repos, func(a, b *repo_model.Repository) bool { return a.ID == b.ID }) {
			return now, held, release, nil
		}
		release()
		repos = now
		if len(repos) == 0 {
			return nil, nil, nil, ErrNoRepos
		}
	}
	return nil, nil, nil, errReposChanged
}

// errReposChanged is a share whose repositories changed while their write locks were taken, twice.
var errReposChanged = errors.New("the repositories on the share changed while their writes were paused")

// TakeWith takes a snapshot of the project's share and records it, with the repositories it holds. With
// opts.PauseWrites the writes of every repository on the share are paused for the snapshot call only, and the row
// says whether they were (WritesPaused).
func TakeWith(ctx context.Context, group *repo_model.RepoGroup, opts TakeOptions) (*repo_model.ProjectSnapshot, error) {
	reason := opts.Reason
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
	// The pause is taken under the share lock: a secret purge holds a repository's write lock before it waits for the
	// share lock, so the pause waits for it only until the timeout and the snapshot is then crash-consistent.
	outcome := pauseOff
	var paused context.Context
	var releasePause func() bool
	if opts.PauseWrites > 0 {
		var pausedRepos []*repo_model.Repository
		var release func() bool
		pausedRepos, paused, release, err = pause(ctx, group, share, repos, opts.PauseWrites)
		switch {
		case err == nil:
			outcome, repos, releasePause = pausePaused, pausedRepos, release
			defer release()
		case errors.Is(err, ErrNoRepos), ctx.Err() != nil:
			return nil, err
		case opts.RequirePause && errors.Is(err, repo_module.ErrWriteBusy):
			return nil, ErrWritesBusy
		case opts.RequirePause:
			return nil, err
		default:
			// the schedule never misses a snapshot for a pause: it takes a crash-consistent one
			outcome = pauseBusy
			log.Warn("Snapshot of project %d: the writes of its repositories couldn't be paused (%v), taking a crash-consistent snapshot", group.ID, err)
		}
	}
	// the clock retention counts with, read before the snapshot: a purge that ended later may not be in it
	started := timeutil.TimeStampNow()
	// the call runs on ctx, not on the pause's context: the end of the hold must not cancel it
	snap, err := snapshotter.CreateSnapshot(ctx, share)
	if outcome == pausePaused {
		lost := paused.Err() != nil // read before the release, which ends it
		if whole := releasePause(); !whole || lost {
			outcome = pauseExpired
		}
	}
	if err != nil {
		return nil, err
	}
	if outcome == pauseExpired {
		log.Warn("Snapshot of project %d: the writes were paused for longer than %v (or a lock was lost), recorded as crash-consistent", group.ID, setting.Backups.ProjectSnapshotWritePauseMaxHold)
	}
	row := &repo_model.ProjectSnapshot{
		GroupID: group.ID, OwnerID: group.OwnerID, Share: share, SnapshotID: snap.ID, CreatedUnix: started,
		WritesPaused: outcome == pausePaused,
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
			"writes_paused": row.WritesPaused, "pause": outcome,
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
		pause := setting.Backups.ProjectSnapshotWritePause
		if _, err := TakeWith(ctx, group, TakeOptions{Reason: "schedule", PauseWrites: pause}); err != nil && !errors.Is(err, ErrNoRepos) && !errors.Is(err, util.ErrAlreadyExist) {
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
