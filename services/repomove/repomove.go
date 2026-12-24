// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package repomove moves one repository to another storage location (see docs/storage-layout.md): it fills a copy
// with fetches while users keep working, then switches the repository over under its write lock.
package repomove

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/log"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
)

// moveQueue holds the IDs of moves to run (or resume).
var moveQueue *queue.WorkerPoolQueue[int64]

// Enqueue queues a move to run. Tests replace it to run a move step by step.
var Enqueue = func(_ context.Context, id int64) error {
	if moveQueue == nil {
		return errors.New("the repository move queue is not running")
	}
	return moveQueue.Push(id)
}

// Init starts the queue of moves and queues the moves that still run, so they resume after a restart.
func Init(ctx context.Context) error {
	cfg, err := setting.GetQueueSettings(setting.CfgProvider, "repo_move")
	if err != nil {
		return err
	}
	// a batch runs its moves one after another: one move per batch and a worker for every move that may run at once
	cfg.BatchLength = 1
	cfg.MaxWorkers = max(cfg.MaxWorkers, setting.RepoStorage.ProjectMoveConcurrency)
	moveQueue, err = queue.NewWorkerPoolQueueWithContext(graceful.GetManager().ShutdownContext(), "repo_move", cfg, func(ids ...int64) []int64 {
		for _, id := range ids {
			if err := Run(graceful.GetManager().ShutdownContext(), id); err != nil {
				log.Error("Repository move %d: %v", id, err)
			}
		}
		if err := Dispatch(graceful.GetManager().ShutdownContext()); err != nil {
			log.Error("Starting waiting repository moves: %v", err)
		}
		return nil
	}, true)
	if err != nil {
		return err
	}
	queue.GetManager().AddManagedQueue(moveQueue)
	go graceful.GetManager().RunWithCancel(moveQueue)
	return Resume(ctx)
}

// Resume queues every move that still runs: at start, and from the cron task, which picks up the moves of an
// instance that died.
func Resume(ctx context.Context) error {
	ids, err := repo_model.FindActiveRepoMoveIDs(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := Enqueue(ctx, id); err != nil && !errors.Is(err, queue.ErrAlreadyInQueue) {
			return err
		}
	}
	return Dispatch(ctx)
}

// Dispatch starts waiting moves (the ones a project's move to another organization queued) while fewer than
// STORAGE_PROJECT_MOVE_CONCURRENCY of them run and, with STORAGE_PROJECT_MOVE_BANDWIDTH set, while they copied less
// than an hour of it in the last hour, and only once their target share is ready (CreateShare). It runs after every
// move, at start and from the cron task; on one instance at a time, so the slots hold across instances.
func Dispatch(ctx context.Context) error {
	ok, held, release, err := globallock.TryLock(ctx, "repo_move_dispatch")
	if err != nil || !ok {
		return err // busy: the instance holding it dispatches
	}
	defer release()
	var notReady []string // the target shares not ready in this pass: their moves wait for the next one
	for {
		running, err := repo_model.CountRunningProjectMoves(held)
		if err != nil || running >= int64(setting.RepoStorage.ProjectMoveConcurrency) {
			return err
		}
		if limit := setting.RepoStorage.ProjectMoveBandwidth; limit > 0 {
			copied, err := repo_model.ProjectMoveBytesSince(held, timeutil.TimeStampNow().AddDuration(-time.Hour))
			if err != nil || copied >= limit*3600 {
				return err
			}
		}
		m, err := repo_model.NextWaitingRepoMove(held, notReady)
		if err != nil || m == nil {
			return err
		}
		// a move takes a slot only once its target share is there: an account being created (or held back by its
		// limit) would hold the slot for minutes, for every project of the installation
		if err := repostorage.GetProvider().CreateShare(held, m.TargetShare); repostorage.IsErrShareNotReady(err) {
			notReady = append(notReady, m.TargetShare)
			continue
		} else if err != nil {
			// it will never be ready (e.g. the destination organization was deleted): the move fails, as it did when
			// the copy prepared its target
			log.Error("Repository move %d: prepare the target: %v", m.ID, err)
			if err := stop(held, m, repo_model.RepoMoveFailed, fmt.Sprintf("prepare the target: %v", err)); err != nil &&
				!errors.Is(err, repo_model.ErrRepoMoveStateChanged) {
				return err
			}
			continue
		}
		m.State = repo_model.RepoMoveQueued
		if err := repo_model.UpdateRepoMove(held, m, []string{repo_model.RepoMoveWaiting}); err != nil {
			if errors.Is(err, repo_model.ErrRepoMoveStateChanged) {
				continue // cancelled meanwhile
			}
			return err
		}
		if err := Enqueue(held, m.ID); err != nil && !errors.Is(err, queue.ErrAlreadyInQueue) {
			return err // queued: Resume picks it up
		}
	}
}

// ErrMoveRefused is a move, cancel or rollback that isn't possible; its message is for the user.
type ErrMoveRefused struct{ Reason string }

func (e ErrMoveRefused) Error() string { return e.Reason }

func (e ErrMoveRefused) Unwrap() error { return util.ErrInvalidArgument }

// Start checks and stores a move of repo to targetShare (a by-id share: p-<project>, o-<org>-direct, u-<user>), records
// it and queues it. doer must be an admin of repo (the caller checks) and may create repositories where the share
// belongs; a nil doer is the command line, which may do anything. With readOnly the repository refuses changes of its
// git data until the move ends.
func Start(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, targetShare string, readOnly bool) (*repo_model.RepoMove, error) {
	if err := checkRepo(repo); err != nil {
		return nil, err
	}
	if targetShare == repostorage.LegacyShare || !repostorage.ValidShare(targetShare) {
		return nil, ErrMoveRefused{"the target must be a by-id share: p-<project ID>, o-<organization ID>-direct or u-<user ID>"}
	}
	if targetShare == repo.StorageShare {
		return nil, ErrMoveRefused{"the repository is on that share already"}
	}
	if err := checkTarget(ctx, doer, repo, targetShare); err != nil {
		return nil, err
	}
	m := &repo_model.RepoMove{
		RepoID: repo.ID, DoerID: doerID(doer), ReadOnly: readOnly,
		SourceShare: repo.StorageShare, SourceFolder: repo.StorageFolder,
		TargetShare: targetShare, TargetFolder: strconv.FormatInt(repo.ID, 10) + ".git",
	}
	if _, err := os.Stat(m.TargetPath()); !os.IsNotExist(err) {
		return nil, ErrMoveRefused{"the target folder exists already"}
	}
	return m, insert(ctx, repo, m)
}

// Rollback moves repo back to where a done move took it from, within the retention period: the kept copy is filled
// again with what changed since, then switched to.
func Rollback(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, moveID int64) (*repo_model.RepoMove, error) {
	if err := checkRepo(repo); err != nil {
		return nil, err
	}
	done, err := repo_model.GetRepoMove(ctx, repo.ID, moveID)
	if err != nil {
		return nil, err
	}
	if done.State != repo_model.RepoMoveDone || done.RetainUntil == 0 {
		return nil, ErrMoveRefused{"only a finished move whose old copy is still kept can be rolled back"}
	}
	if repo.StorageShare != done.TargetShare || repo.StorageFolder != done.TargetFolder {
		return nil, ErrMoveRefused{"the repository moved again since"}
	}
	if done.SourceShare == repostorage.LegacyShare && done.SourceFolder != repo_model.LegacyStorageFolder(repo.OwnerName, repo.GroupName, repo.Name) {
		return nil, ErrMoveRefused{"the repository was renamed since the move: its old copy is no longer at the path of its names"}
	}
	if done.SourceShare != repostorage.LegacyShare {
		if err := checkTarget(ctx, doer, repo, done.SourceShare); err != nil {
			return nil, err
		}
	}
	if _, err := os.Stat(keptPath(done)); err != nil {
		return nil, ErrMoveRefused{"the old copy is gone"}
	}
	m := &repo_model.RepoMove{
		RepoID: repo.ID, DoerID: doerID(doer), RollbackOf: done.ID,
		SourceShare: repo.StorageShare, SourceFolder: repo.StorageFolder,
		TargetShare: done.SourceShare, TargetFolder: done.SourceFolder,
	}
	return m, insert(ctx, repo, m)
}

// Cancel stops a move before its cutover: the copy made so far is removed (a rollback keeps the old copy).
func Cancel(ctx context.Context, repo *repo_model.Repository, moveID int64) (*repo_model.RepoMove, error) {
	m, err := repo_model.GetRepoMove(ctx, repo.ID, moveID)
	if err != nil {
		return nil, err
	}
	cancellable := []string{repo_model.RepoMoveWaiting, repo_model.RepoMoveQueued, repo_model.RepoMoveCopying}
	if !slices.Contains(cancellable, m.State) {
		return nil, ErrMoveRefused{"only a move that hasn't started its cutover can be cancelled"}
	}
	m.State = repo_model.RepoMoveCancelling
	if err := repo_model.UpdateRepoMove(ctx, m, cancellable); err != nil {
		if errors.Is(err, repo_model.ErrRepoMoveStateChanged) {
			return nil, ErrMoveRefused{"only a move that hasn't started its cutover can be cancelled"}
		}
		return nil, err
	}
	return m, Enqueue(ctx, m.ID)
}

func checkRepo(repo *repo_model.Repository) error {
	if repo.IsTrashed() || repo.Status != repo_model.RepositoryReady {
		return ErrMoveRefused{"the repository is not ready to be moved"}
	}
	return nil
}

func doerID(doer *user_model.User) int64 {
	if doer == nil {
		return 0
	}
	return doer.ID
}

// checkTarget checks that share is one gitdepo creates for an existing owner or project, and that doer may create
// repositories there.
// checkTarget refuses a share the doer may not move repo to: site admins move anywhere, anyone else only to a share
// of the repository's own owner where they can create repositories (an organization's repository never lands in a
// personal share).
func checkTarget(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, share string) error {
	var orgID, userID int64
	switch {
	case strings.HasPrefix(share, "p-"):
		// p-<project> or, after a move to another organization, p-<project>-o<organization>: only the project's own
		idText, _, _ := strings.Cut(strings.TrimPrefix(share, "p-"), "-")
		id, err := strconv.ParseInt(idText, 10, 64)
		if err != nil {
			return ErrMoveRefused{"unknown share"}
		}
		group := new(repo_model.RepoGroup)
		if has, err := db.GetEngine(ctx).ID(id).Get(group); err != nil {
			return err
		} else if !has || group.StorageShare() != share {
			return ErrMoveRefused{"unknown share"}
		}
		orgID = group.OwnerID
	case strings.HasPrefix(share, "o-") && strings.HasSuffix(share, "-direct"):
		id, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(share, "o-"), "-direct"), 10, 64)
		if err != nil {
			return ErrMoveRefused{"unknown share"}
		}
		orgID = id
	case strings.HasPrefix(share, "u-"):
		id, err := strconv.ParseInt(strings.TrimPrefix(share, "u-"), 10, 64)
		if err != nil {
			return ErrMoveRefused{"unknown share"}
		}
		userID = id
	default:
		return ErrMoveRefused{"unknown share"}
	}
	owner, err := user_model.GetUserByID(ctx, orgID+userID)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			return ErrMoveRefused{"unknown share"}
		}
		return err
	}
	if (orgID != 0) != owner.IsOrganization() {
		return ErrMoveRefused{"unknown share"}
	}
	if doer == nil || doer.IsAdmin {
		return nil
	}
	if owner.ID != repo.OwnerID {
		return ErrMoveRefused{"the share must belong to the repository's owner"}
	}
	if userID != 0 {
		if doer.ID != userID {
			return ErrMoveRefused{"you may not create repositories where that share belongs"}
		}
		return nil
	}
	ok, err := organization.CanCreateOrgRepo(ctx, orgID, doer.ID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrMoveRefused{"you may not create repositories where that share belongs"}
	}
	return nil
}

func insert(ctx context.Context, repo *repo_model.Repository, m *repo_model.RepoMove) error {
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := repo_model.InsertRepoMove(ctx, m); err != nil {
			return err
		}
		return record(ctx, "repo.storage.move_started", repo, m, nil)
	}); err != nil {
		if errors.Is(err, repo_model.ErrRepoMoveActive) {
			return ErrMoveRefused{"the repository is being moved already"}
		}
		return err
	}
	return Enqueue(ctx, m.ID)
}

// record writes an audit entry about move m of repo.
func record(ctx context.Context, action string, repo *repo_model.Repository, m *repo_model.RepoMove, data map[string]any) error {
	if data == nil {
		data = map[string]any{}
	}
	data["move_id"], data["from_share"], data["to_share"] = m.ID, m.SourceShare, m.TargetShare
	if m.ReadOnly {
		data["read_only"] = true
	}
	if m.RollbackOf != 0 {
		data["rollback_of"] = m.RollbackOf
	}
	return repo_model.RecordRepo(ctx, action, repo, data)
}

// systemCtx is the audit actor of the work a move does in the background.
func systemCtx(ctx context.Context) context.Context {
	return audit_model.WithSystem(ctx, "repo-move")
}

// Cleanup removes the kept old copies of done moves whose retention ended. It never removes a repository's current
// location, nor the target of a rollback that runs.
func Cleanup(ctx context.Context) error {
	moves, err := repo_model.FindExpiredRepoMoves(ctx, timeutil.TimeStampNow())
	if err != nil {
		return err
	}
	for _, m := range moves {
		if err := cleanupOne(ctx, m); err != nil {
			log.Error("Removing the old copy of repository move %d: %v", m.ID, err)
		}
	}
	return nil
}

func cleanupOne(ctx context.Context, m *repo_model.RepoMove) error {
	_, err := RemoveKeptCopy(ctx, m)
	return err
}

// RemoveKeptCopy removes the old copy a done move keeps, before its retention ends, unless a rollback of the move is
// filling it now. It reports whether it did.
func RemoveKeptCopy(ctx context.Context, m *repo_model.RepoMove) (bool, error) {
	share, folder, err := repo_model.GetStorageLocation(ctx, m.RepoID)
	if err != nil && !repo_model.IsErrRepoNotExist(err) {
		return false, err
	}
	if err == nil && share == m.SourceShare && folder == m.SourceFolder {
		return false, fmt.Errorf("the old copy is the repository's location")
	}
	// ends the retention unless a rollback is filling the old copy now, in one statement: a rollback started later
	// finds no retention and is refused at its switch
	if released, err := repo_model.ReleaseRepoMoveCopy(ctx, m.ID); err != nil || !released {
		return false, err
	}
	for _, p := range []string{keptPath(m), repostorage.WikiPath(keptPath(m))} {
		if err := removeCopy(p); err != nil {
			return false, err
		}
	}
	return true, nil
}

// CronCheck resumes moves an instance left (its lock is free again) and removes old copies whose retention ended.
func CronCheck(ctx context.Context) error {
	if err := Resume(ctx); err != nil {
		return err
	}
	return Cleanup(ctx)
}

// settingRetention is the retention of the old copy of a move that finishes now.
func settingRetention() timeutil.TimeStamp {
	return timeutil.TimeStampNow().AddDuration(setting.RepoStorage.MoveRetention)
}
