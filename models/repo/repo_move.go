// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"
	"errors"
	"slices"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// States of a RepoMove (see docs/storage-layout.md). Waiting, queued, copying, cancelling and cutover are active: a
// repository has at most one active move.
//
// llu:TrKeysSuffix repo.settings.storage.state.
const (
	RepoMoveWaiting    = "waiting"    // one of a project's moves, waiting for a slot (see repomove.Dispatch)
	RepoMoveQueued     = "queued"     // created, nothing copied yet
	RepoMoveCopying    = "copying"    // filling the target with fetches, without a lock
	RepoMoveCancelling = "cancelling" // asked to stop before cutover: the target is removed
	RepoMoveCutover    = "cutover"    // the switch, under the repository's write lock
	RepoMoveDone       = "done"       // switched: the source is kept read-only until RetainUntil, then removed
	RepoMoveFailed     = "failed"     // stopped before the switch: the source is untouched, the target removed
	RepoMoveCancelled  = "cancelled"  // stopped by request before the switch
	RepoMoveRolledBack = "rolled_back"
)

// RepoMoveActiveStates are the states of a move that still runs.
var RepoMoveActiveStates = []string{RepoMoveWaiting, RepoMoveQueued, RepoMoveCopying, RepoMoveCancelling, RepoMoveCutover}

// RepoMove copies one repository to another storage location and switches it there.
type RepoMove struct { //revive:disable-line:exported
	ID     int64 `xorm:"pk autoincr"`
	RepoID int64 `xorm:"INDEX NOT NULL"`
	// Active is RepoID while the move runs and -ID afterwards: it is unique, so a repository has one active move.
	Active       int64  `xorm:"UNIQUE NOT NULL"`
	DoerID       int64  `xorm:"NOT NULL DEFAULT 0"`
	State        string `xorm:"VARCHAR(16) INDEX NOT NULL"`
	SourceShare  string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	SourceFolder string `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	TargetShare  string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	TargetFolder string `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	// RollbackOf is the move this one reverses: its target is that move's kept source, which it fills again.
	RollbackOf int64 `xorm:"NOT NULL DEFAULT 0"`
	// GroupID is the project whose move to another organization queued this move (it waits for a slot); 0 for a move
	// someone started for the repository alone.
	GroupID int64 `xorm:"INDEX NOT NULL DEFAULT 0"`
	// ReadOnly makes the repository refuse changes of its git data until the move ends (see IsReadOnlyForMove).
	ReadOnly bool `xorm:"NOT NULL DEFAULT false"`
	Rounds   int  `xorm:"NOT NULL DEFAULT 0"` // fetches into the target so far
	// BytesCopied is the size of the target (with its wiki) after the last fetch
	BytesCopied int64  `xorm:"NOT NULL DEFAULT 0"`
	Error       string `xorm:"TEXT"`
	// RetainUntil is when the kept source of a done move is removed; 0 once it is (or for a move that never switched).
	RetainUntil timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
	Created     timeutil.TimeStamp `xorm:"created NOT NULL DEFAULT 0"`
	Updated     timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"`
	Finished    timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func init() {
	db.RegisterModel(new(RepoMove))
}

// IsActive reports whether the move still runs.
func (m *RepoMove) IsActive() bool {
	return slices.Contains(RepoMoveActiveStates, m.State)
}

// SourcePath is the directory the move copies from.
func (m *RepoMove) SourcePath() string {
	return locationPath(m.SourceShare, m.SourceFolder)
}

// TargetPath is the directory the move copies to.
func (m *RepoMove) TargetPath() string {
	return locationPath(m.TargetShare, m.TargetFolder)
}

func locationPath(share, folder string) string {
	return (&Repository{StorageShare: share, StorageFolder: folder}).RepoPath()
}

// ErrRepoMoveActive refuses a second active move of a repository.
var ErrRepoMoveActive = util.NewInvalidArgumentErrorf("the repository is being moved already")

// InsertRepoMove stores a new queued move (waiting, for one of a project's moves), refusing it while the repository
// has an active one.
func InsertRepoMove(ctx context.Context, m *RepoMove) error {
	m.State, m.Active = RepoMoveQueued, m.RepoID
	if m.GroupID != 0 {
		m.State = RepoMoveWaiting
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		has, err := db.GetEngine(ctx).Where("active = ?", m.RepoID).Exist(new(RepoMove))
		if err != nil {
			return err
		}
		if has {
			return ErrRepoMoveActive
		}
		if _, err := db.GetEngine(ctx).Insert(m); err != nil {
			if has, _ := db.GetEngine(ctx).Where("active = ?", m.RepoID).Exist(new(RepoMove)); has {
				return ErrRepoMoveActive
			}
			return err
		}
		return nil
	})
}

// GetRepoMove returns a move of the repository; another repository's move is not found.
func GetRepoMove(ctx context.Context, repoID, id int64) (*RepoMove, error) {
	m := new(RepoMove)
	has, err := db.GetEngine(ctx).Where("id = ? AND repo_id = ?", id, repoID).Get(m)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, util.NewNotExistErrorf("repository move %d does not exist", id)
	}
	return m, nil
}

// GetRepoMoveByID returns a move by its ID, for the job that runs it.
func GetRepoMoveByID(ctx context.Context, id int64) (*RepoMove, error) {
	m := new(RepoMove)
	has, err := db.GetEngine(ctx).ID(id).Get(m)
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, util.NewNotExistErrorf("repository move %d does not exist", id)
	}
	return m, nil
}

// FindRepoMoves lists the moves of a repository, newest first.
func FindRepoMoves(ctx context.Context, repoID int64) ([]*RepoMove, error) {
	moves := make([]*RepoMove, 0, 4)
	return moves, db.GetEngine(ctx).Where("repo_id = ?", repoID).Desc("id").Find(&moves)
}

// FindActiveRepoMoveIDs lists the moves that still run, to resume them; waiting moves start only by
// repomove.Dispatch.
func FindActiveRepoMoveIDs(ctx context.Context) ([]int64, error) {
	var ids []int64
	return ids, db.GetEngine(ctx).Table("repo_move").In("state", repoMoveRunningStates).Cols("id").Find(&ids)
}

// HasRunningRepoMove reports whether the repository is being copied or switched: a move waiting for a slot touches
// nothing yet, so maintenance and pushes go on.
func HasRunningRepoMove(ctx context.Context, repoID int64) (bool, error) {
	return db.GetEngine(ctx).Where("active = ? AND state <> ?", repoID, RepoMoveWaiting).Exist(new(RepoMove))
}

// GetRunningRepoMove returns the move of the repository that is being copied or switched, nil if none is.
func GetRunningRepoMove(ctx context.Context, repoID int64) (*RepoMove, error) {
	m := new(RepoMove)
	if has, err := db.GetEngine(ctx).Where("active = ? AND state <> ?", repoID, RepoMoveWaiting).Get(m); err != nil || !has {
		return nil, err
	}
	return m, nil
}

// CancelWaitingRepoMove cancels the move of repo that waits for a slot, if there is one, in the transaction of ctx:
// a repository that leaves its project (a root move, a transfer, the trash) no longer goes to the project's share.
func CancelWaitingRepoMove(ctx context.Context, repo *Repository, reason string) error {
	m := new(RepoMove)
	if has, err := db.GetEngine(ctx).Where("active = ? AND state = ?", repo.ID, RepoMoveWaiting).Get(m); err != nil || !has {
		return err
	}
	m.State, m.Error, m.Finished = RepoMoveCancelled, reason, timeutil.TimeStampNow()
	if err := UpdateRepoMove(ctx, m, []string{RepoMoveWaiting}, "error", "finished"); err != nil {
		return err
	}
	return RecordRepo(ctx, "repo.storage.move_cancelled", repo, map[string]any{
		"move_id": m.ID, "from_share": m.SourceShare, "to_share": m.TargetShare, "reason": reason,
	})
}

// HasActiveRepoMove reports whether the repository has a move that hasn't ended, one waiting for a slot included.
func HasActiveRepoMove(ctx context.Context, repoID int64) (bool, error) {
	return db.GetEngine(ctx).Where("active = ?", repoID).Exist(new(RepoMove))
}

// FindRecentRepoMoves lists the moves of every repository (of the moves a project's move to another organization
// queued, if groupID isn't 0): the ones that run first, then the newest, at most limit.
func FindRecentRepoMoves(ctx context.Context, groupID int64, limit int) ([]*RepoMove, error) {
	moves := make([]*RepoMove, 0, limit)
	sess := db.GetEngine(ctx).OrderBy("active > 0 DESC, id DESC").Limit(limit)
	if groupID != 0 {
		sess = sess.Where("group_id = ?", groupID)
	}
	return moves, sess.Find(&moves)
}

// repoMoveRunningStates are the states of a move that is being copied or switched (a project's one took a slot).
var repoMoveRunningStates = []string{RepoMoveQueued, RepoMoveCopying, RepoMoveCancelling, RepoMoveCutover}

// CountRunningProjectMoves counts the moves queued by projects' moves that took a slot and still run.
func CountRunningProjectMoves(ctx context.Context) (int64, error) {
	return db.GetEngine(ctx).Where(builder.Neq{"group_id": 0}.And(builder.In("state", repoMoveRunningStates))).Count(new(RepoMove))
}

// ProjectMoveBytesSince sums what the moves queued by projects' moves copied, of those that still run or finished
// since the given time. A move counts with all it copied, also before that time, so a long move throttles more than
// its share of the window: the limit is never exceeded, only reached early.
func ProjectMoveBytesSince(ctx context.Context, since timeutil.TimeStamp) (int64, error) {
	return db.GetEngine(ctx).Where(builder.Neq{"group_id": 0}.And(builder.Or(
		builder.In("state", repoMoveRunningStates), builder.Gte{"finished": since},
	))).SumInt(new(RepoMove), "bytes_copied")
}

// NextWaitingRepoMove returns the oldest waiting move to a share not in skipShares, nil if none waits.
func NextWaitingRepoMove(ctx context.Context, skipShares []string) (*RepoMove, error) {
	m := new(RepoMove)
	cond := builder.Eq{"state": RepoMoveWaiting}.And(builder.NotIn("target_share", skipShares))
	if has, err := db.GetEngine(ctx).Where(cond).OrderBy("id").Get(m); err != nil || !has {
		return nil, err
	}
	return m, nil
}

// IsReadOnlyForMove reports whether the repository refuses changes of its git data because a move asked for it: from
// the move's start until it ends (switched, failed or cancelled).
func IsReadOnlyForMove(ctx context.Context, repoID int64) (bool, error) {
	return db.GetEngine(ctx).Where("active = ? AND read_only = ?", repoID, true).Exist(new(RepoMove))
}

// FindExpiredRepoMoves lists the done moves whose kept source is due for removal: its retention ended or the
// repository was deleted.
func FindExpiredRepoMoves(ctx context.Context, now timeutil.TimeStamp) ([]*RepoMove, error) {
	moves := make([]*RepoMove, 0, 8)
	// a deleted repository's old copy goes at once
	gone := builder.NotExists(builder.Select("1").From("repository").Where(builder.Expr("repository.id = repo_move.repo_id")))
	return moves, db.GetEngine(ctx).Where(builder.Eq{"state": RepoMoveDone}.And(builder.Gt{"retain_until": 0},
		builder.Or(builder.Lte{"retain_until": now}, gone))).Find(&moves)
}

// ErrRepoMoveStateChanged is returned when a move is no longer in the state a change expected: someone else changed
// it meanwhile (a cancel, another instance).
var ErrRepoMoveStateChanged = errors.New("the repository move changed meanwhile")

// UpdateRepoMove writes cols of m if its state is still one of from; m.State is the new state. An end state also ends
// the move's claim to be the repository's active one.
func UpdateRepoMove(ctx context.Context, m *RepoMove, from []string, cols ...string) error {
	if !m.IsActive() {
		m.Active = -m.ID
		cols = append(cols, "active")
	}
	n, err := db.GetEngine(ctx).Where("id = ?", m.ID).In("state", from).Cols(append(cols, "state")...).Update(m)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrRepoMoveStateChanged
	}
	return nil
}

// ReleaseRepoMoveCopy ends the retention of a done move's old copy, so it can be removed, unless a rollback of the move
// is active: one statement, so a rollback and the removal never both proceed. It reports whether it did.
func ReleaseRepoMoveCopy(ctx context.Context, id int64) (bool, error) {
	// the derived table lets MySQL read repo_move in an UPDATE of it
	active := builder.Select("1").From(builder.Select("id").From("repo_move").
		Where(builder.Eq{"rollback_of": id, "state": RepoMoveActiveStates}), "r")
	n, err := db.GetEngine(ctx).Where(builder.Eq{"id": id, "state": RepoMoveDone}.And(builder.Gt{"retain_until": 0}, builder.NotExists(active))).
		Cols("retain_until").Update(&RepoMove{})
	return n == 1, err
}

// RollBackRepoMove marks a done move as rolled back by the switch of its rollback, only while its old copy is still
// retained: a copy the cleanup released may be gone.
func RollBackRepoMove(ctx context.Context, id int64) error {
	n, err := db.GetEngine(ctx).Where(builder.Eq{"id": id, "state": RepoMoveDone}.And(builder.Gt{"retain_until": 0})).
		Cols("state", "retain_until").Update(&RepoMove{State: RepoMoveRolledBack})
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrRepoMoveStateChanged
	}
	return nil
}
