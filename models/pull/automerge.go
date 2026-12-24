// Copyright 2022 Gitea. All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"context"
	"fmt"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/log"
	"forgejo.org/modules/timeutil"

	"xorm.io/builder"
)

// AutoMerge represents a pull request scheduled for merging when checks succeed
type AutoMerge struct {
	ID                     int64                 `xorm:"pk autoincr"`
	PullID                 int64                 `xorm:"UNIQUE"`
	DoerID                 int64                 `xorm:"INDEX NOT NULL"`
	Doer                   *user_model.User      `xorm:"-"`
	MergeStyle             repo_model.MergeStyle `xorm:"varchar(30)"`
	Message                string                `xorm:"LONGTEXT"`
	DeleteBranchAfterMerge bool                  `xorm:"NOT NULL DEFAULT false"`
	ScheduledAfterUnix     timeutil.TimeStamp    `xorm:"NOT NULL DEFAULT 0"`     // 0 = merge as soon as possible
	HeadCommitID           string                `xorm:"VARCHAR(64)"`            // only merge this head; set for scheduled merges
	GiveUpAfterUnix        timeutil.TimeStamp    `xorm:"NOT NULL DEFAULT 0"`     // 0 = no deadline; cancelled when it passes
	SkipMergeForward       bool                  `xorm:"NOT NULL DEFAULT false"` // the merge is not merged forward
	CreatedUnix            timeutil.TimeStamp    `xorm:"created"`
}

// TableName return database table name for xorm
func (AutoMerge) TableName() string {
	return "pull_auto_merge"
}

func init() {
	db.RegisterModel(new(AutoMerge))
}

// ErrAlreadyScheduledToAutoMerge represents a "PullRequestHasMerged"-error
type ErrAlreadyScheduledToAutoMerge struct {
	PullID int64
}

func (err ErrAlreadyScheduledToAutoMerge) Error() string {
	return fmt.Sprintf("pull request is already scheduled to auto merge when checks succeed [pull_id: %d]", err.PullID)
}

// IsErrAlreadyScheduledToAutoMerge checks if an error is a ErrAlreadyScheduledToAutoMerge.
func IsErrAlreadyScheduledToAutoMerge(err error) bool {
	_, ok := err.(ErrAlreadyScheduledToAutoMerge)
	return ok
}

// ScheduleAutoMerge schedules a pull request to be merged when all checks succeed
func ScheduleAutoMerge(ctx context.Context, doer *user_model.User, pullID int64, style repo_model.MergeStyle, message string, deleteBranch bool, scheduledAfter, giveUpAfter timeutil.TimeStamp, headCommitID string, skipMergeForward bool) error {
	// Check if we already have a merge scheduled for that pull request
	if exists, _, err := GetScheduledMergeByPullID(ctx, pullID); err != nil {
		return err
	} else if exists {
		return ErrAlreadyScheduledToAutoMerge{PullID: pullID}
	}

	scheduledPRM, err := db.GetEngine(ctx).Insert(&AutoMerge{
		DoerID:                 doer.ID,
		PullID:                 pullID,
		MergeStyle:             style,
		Message:                message,
		DeleteBranchAfterMerge: deleteBranch,
		ScheduledAfterUnix:     scheduledAfter,
		HeadCommitID:           headCommitID,
		GiveUpAfterUnix:        giveUpAfter,
		SkipMergeForward:       skipMergeForward,
	})
	log.Trace("ScheduleAutoMerge %+v for PR %d", scheduledPRM, pullID)

	return err
}

// GetScheduledMergeByPullID gets a scheduled pull request merge by pull request id
func GetScheduledMergeByPullID(ctx context.Context, pullID int64) (bool, *AutoMerge, error) {
	scheduledPRM := &AutoMerge{}
	exists, err := db.GetEngine(ctx).Where("pull_id = ?", pullID).Get(scheduledPRM)
	if err != nil || !exists {
		return false, nil, err
	}

	doer, err := user_model.GetPossibleUserByID(ctx, scheduledPRM.DoerID)
	if user_model.IsErrUserNotExist(err) {
		doer = user_model.NewGhostUser()
	} else if err != nil {
		return false, nil, err
	}

	log.Trace("GetScheduledMergeByPullID found %+v for PR %d", scheduledPRM, pullID)

	scheduledPRM.Doer = doer
	return true, scheduledPRM, nil
}

// DeleteScheduledAutoMerge delete a scheduled pull request
func DeleteScheduledAutoMerge(ctx context.Context, pullID int64) error {
	exist, scheduledPRM, err := GetScheduledMergeByPullID(ctx, pullID)
	if err != nil {
		return err
	} else if !exist {
		return db.ErrNotExist{Resource: "auto_merge", ID: pullID}
	}

	log.Trace("DeleteScheduledAutoMerge %+v for PR %d", scheduledPRM, pullID)

	_, err = db.GetEngine(ctx).ID(scheduledPRM.ID).Delete(&AutoMerge{})
	return err
}

// DeleteAutoMergeByID deletes an auto merge by its own ID and reports whether this call deleted it
func DeleteAutoMergeByID(ctx context.Context, id int64) (bool, error) {
	affected, err := db.GetEngine(ctx).ID(id).Delete(&AutoMerge{})
	return affected == 1, err
}

// TakeDueScheduledAutoMerges clears the time of the scheduled merges that are due and returns their pull IDs,
// so they become normal auto merges. A row is only returned by the caller that cleared it.
func TakeDueScheduledAutoMerges(ctx context.Context, now timeutil.TimeStamp) ([]int64, error) {
	var due []*AutoMerge
	if err := db.GetEngine(ctx).Where("scheduled_after_unix > 0 AND scheduled_after_unix <= ?", now).Find(&due); err != nil {
		return nil, err
	}
	pullIDs := make([]int64, 0, len(due))
	for _, am := range due {
		affected, err := db.GetEngine(ctx).Table("pull_auto_merge").
			Where("id = ? AND scheduled_after_unix = ?", am.ID, am.ScheduledAfterUnix).
			Update(map[string]any{"scheduled_after_unix": 0})
		if err != nil {
			return nil, err
		}
		if affected == 1 {
			pullIDs = append(pullIDs, am.PullID)
		}
	}
	return pullIDs, nil
}

// TakeExpiredScheduledAutoMerges deletes the scheduled merges whose deadline has passed and returns them.
// A row is only returned by the caller that deleted it.
func TakeExpiredScheduledAutoMerges(ctx context.Context, now timeutil.TimeStamp) ([]*AutoMerge, error) {
	var expired []*AutoMerge
	// a read-only storage move of the repository holds them until it ends
	inReadOnlyMove := builder.Exists(builder.Select("1").From("pull_request").InnerJoin("repo_move", "repo_move.active = pull_request.base_repo_id").
		Where(builder.Expr("pull_request.id = pull_auto_merge.pull_id").And(builder.Eq{"repo_move.read_only": true})))
	if err := db.GetEngine(ctx).Where("give_up_after_unix > 0 AND give_up_after_unix <= ?", now).And(builder.Not{inReadOnlyMove}).Find(&expired); err != nil {
		return nil, err
	}
	taken := make([]*AutoMerge, 0, len(expired))
	for _, am := range expired {
		affected, err := db.GetEngine(ctx).Where("id = ? AND give_up_after_unix = ?", am.ID, am.GiveUpAfterUnix).Delete(&AutoMerge{})
		if err != nil {
			return nil, err
		}
		if affected == 1 {
			taken = append(taken, am)
		}
	}
	return taken, nil
}

// FindAutoMergePullIDsByBaseRepoID lists the pull requests of a repository with an auto merge.
func FindAutoMergePullIDsByBaseRepoID(ctx context.Context, repoID int64) ([]int64, error) {
	var ids []int64
	return ids, db.GetEngine(ctx).Table("pull_auto_merge").Join("INNER", "pull_request", "pull_request.id = pull_auto_merge.pull_id").
		Where("pull_request.base_repo_id = ?", repoID).Cols("pull_auto_merge.pull_id").Find(&ids)
}

// GetScheduleByBaseRepoID returns the auto merges of a repository that have a time or a deadline, keyed by pull ID
func GetScheduleByBaseRepoID(ctx context.Context, repoID int64) (map[int64]*AutoMerge, error) {
	var rows []*AutoMerge
	if err := db.GetEngine(ctx).Select("pull_auto_merge.pull_id, pull_auto_merge.scheduled_after_unix, pull_auto_merge.give_up_after_unix").
		Join("INNER", "pull_request", "pull_request.id = pull_auto_merge.pull_id").
		Where("pull_request.base_repo_id = ? AND (pull_auto_merge.scheduled_after_unix > 0 OR pull_auto_merge.give_up_after_unix > 0)", repoID).
		Find(&rows); err != nil {
		return nil, err
	}
	schedule := make(map[int64]*AutoMerge, len(rows))
	for _, am := range rows {
		schedule[am.PullID] = am
	}
	return schedule, nil
}

// ChangeAutoMergeTime sets the times of the auto merge am by its ID, touching nothing else (merge style, message and the
// pinned head stay), and reports whether the row still existed. headCommitID pins an auto merge that had no pin yet.
func ChangeAutoMergeTime(ctx context.Context, am *AutoMerge, scheduledAfter, giveUpAfter timeutil.TimeStamp, headCommitID string) (bool, error) {
	cols := []string{"scheduled_after_unix", "give_up_after_unix"}
	upd := &AutoMerge{ScheduledAfterUnix: scheduledAfter, GiveUpAfterUnix: giveUpAfter}
	if am.HeadCommitID == "" {
		cols = append(cols, "head_commit_id")
		upd.HeadCommitID = headCommitID
	}
	affected, err := db.GetEngine(ctx).ID(am.ID).Cols(cols...).Update(upd)
	return affected == 1, err
}
