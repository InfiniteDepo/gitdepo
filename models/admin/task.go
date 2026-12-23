// Copyright 2019 Gitea. All rights reserved.
// SPDX-License-Identifier: MIT

package admin

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/modules/keying"
	"forgejo.org/modules/migration"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
)

// Task represents a task
type Task struct {
	ID             int64
	DoerID         int64                  `xorm:"index"` // operator
	Doer           *user_model.User       `xorm:"-"`
	OwnerID        int64                  `xorm:"index"` // repo owner id, when creating, the repoID maybe zero
	Owner          *user_model.User       `xorm:"-"`
	RepoID         int64                  `xorm:"index"`
	Repo           *repo_model.Repository `xorm:"-"`
	Type           structs.TaskType
	Status         structs.TaskStatus `xorm:"index"`
	StartTime      timeutil.TimeStamp
	EndTime        timeutil.TimeStamp
	PayloadContent string             `xorm:"TEXT"`
	Message        string             `xorm:"TEXT"` // if task failed, saved the error reason, it could be a JSON string of TranslatableMessage or a plain message
	Created        timeutil.TimeStamp `xorm:"created"`
	Updated        timeutil.TimeStamp `xorm:"updated NOT NULL DEFAULT 0"` // a running migration's heartbeat, see TouchTask
}

func init() {
	db.RegisterModel(new(Task))
}

// TranslatableMessage represents JSON struct that can be translated with a Locale
type TranslatableMessage struct {
	Format string
	Args   []any `json:",omitempty"`
}

// LoadRepo loads repository of the task
func (task *Task) LoadRepo(ctx context.Context) error {
	if task.Repo != nil {
		return nil
	}
	var repo repo_model.Repository
	has, err := db.GetEngine(ctx).ID(task.RepoID).Get(&repo)
	if err != nil {
		return err
	} else if !has {
		return repo_model.ErrRepoNotExist{
			ID: task.RepoID,
		}
	}
	task.Repo = &repo
	return nil
}

// LoadDoer loads do user
func (task *Task) LoadDoer(ctx context.Context) error {
	if task.Doer != nil {
		return nil
	}

	var doer user_model.User
	has, err := db.GetEngine(ctx).ID(task.DoerID).Get(&doer)
	if err != nil {
		return err
	} else if !has {
		return user_model.ErrUserNotExist{
			UID: task.DoerID,
		}
	}
	task.Doer = &doer

	return nil
}

// LoadOwner loads owner user
func (task *Task) LoadOwner(ctx context.Context) error {
	if task.Owner != nil {
		return nil
	}

	var owner user_model.User
	has, err := db.GetEngine(ctx).ID(task.OwnerID).Get(&owner)
	if err != nil {
		return err
	} else if !has {
		return user_model.ErrUserNotExist{
			UID: task.OwnerID,
		}
	}
	task.Owner = &owner

	return nil
}

// UpdateCols updates some columns
func (task *Task) UpdateCols(ctx context.Context, cols ...string) error {
	_, err := db.GetEngine(ctx).ID(task.ID).Cols(cols...).Update(task)
	return err
}

// ClaimTask marks a queued task as running and is false when it isn't queued any more: a queue item can be handled
// twice (a redis queue hands it out again after IN_FLIGHT_TIMEOUT), and only the run that claimed it may run it.
func ClaimTask(ctx context.Context, task *Task) (bool, error) {
	start := timeutil.TimeStampNow()
	n, err := db.GetEngine(ctx).Where("id = ? AND status = ?", task.ID, structs.TaskStatusQueued).Cols("start_time", "status").
		Update(&Task{StartTime: start, Status: structs.TaskStatusRunning})
	if err != nil || n != 1 {
		return false, err
	}
	task.StartTime = start
	task.Status = structs.TaskStatusRunning
	return true, nil
}

// ErrTaskTakenOver is the answer of a write by a run that no longer owns its task: a retry took the task over (see
// ClaimStaleTask) or the task was cancelled.
var ErrTaskTakenOver = errors.New("the task was taken over or cancelled")

// UpdateColsIfClaimed is UpdateCols for the run that claimed the task (ClaimTask set its start time): it writes only
// while the task is still running under that claim, else it is ErrTaskTakenOver.
func (task *Task) UpdateColsIfClaimed(ctx context.Context, cols ...string) error {
	n, err := db.GetEngine(ctx).Where("id = ? AND status = ? AND start_time = ?", task.ID, structs.TaskStatusRunning, task.StartTime).
		Cols(cols...).Update(task)
	if err == nil && n != 1 {
		err = ErrTaskTakenOver
	}
	return err
}

// TouchTask records that the run that claimed the task is still alive; it is ErrTaskTakenOver when the task no longer
// runs under that claim.
func (task *Task) TouchTask(ctx context.Context) error {
	n, err := db.GetEngine(ctx).Where("id = ? AND status = ? AND start_time = ?", task.ID, structs.TaskStatusRunning, task.StartTime).
		Cols("updated").Update(&Task{Updated: timeutil.TimeStampNow()})
	if err == nil && n != 1 {
		err = ErrTaskTakenOver
	}
	return err
}

// CheckClaimed is ErrTaskTakenOver when the task no longer runs under the claim of this run.
func (task *Task) CheckClaimed(ctx context.Context) error {
	var now Task
	has, err := db.GetEngine(ctx).ID(task.ID).Cols("status", "start_time").Get(&now)
	if err == nil && (!has || now.Status != structs.TaskStatusRunning || now.StartTime != task.StartTime) {
		err = ErrTaskTakenOver
	}
	return err
}

// ClaimStaleTask marks a running task without a heartbeat since cutoff as failed, so it can be retried, and is false
// when the task isn't such a task any more: its run is alive, or someone else claimed it. A task without any heartbeat
// (updated = 0: it was running before the upgrade that added it, or an older version runs it) is never stale; Cancel
// and then Retry recover it.
func ClaimStaleTask(ctx context.Context, task *Task, cutoff timeutil.TimeStamp) (bool, error) {
	n, err := db.GetEngine(ctx).NoAutoTime().Where("id = ? AND status = ? AND updated > 0 AND updated < ?", task.ID, structs.TaskStatusRunning, cutoff).
		Cols("status", "message", "end_time").
		Update(&Task{Status: structs.TaskStatusFailed, Message: "abandoned", EndTime: timeutil.TimeStampNow()})
	if err != nil || n != 1 {
		return false, err
	}
	task.Status = structs.TaskStatusFailed
	return true, nil
}

// MigrateConfig returns task config when migrate repository
func (task *Task) MigrateConfig() (*migration.MigrateOptions, error) {
	if task.Type == structs.TaskTypeMigrateRepo {
		var opts migration.MigrateOptions
		err := json.Unmarshal([]byte(task.PayloadContent), &opts)
		if err != nil {
			return nil, err
		}

		key := keying.MigrateTask

		// decrypt credentials
		if opts.CloneAddrEncrypted != "" {
			encryptedCloneAddr, err := base64.RawStdEncoding.DecodeString(opts.CloneAddrEncrypted)
			if err != nil {
				return nil, err
			}

			cloneAddr, err := key.Decrypt(encryptedCloneAddr, keying.ColumnAndJSONSelectorAndID("payload_content", "clone_addr_encrypted", task.ID))
			if err != nil {
				return nil, err
			}

			opts.CloneAddr = string(cloneAddr)
		}
		if opts.AuthPasswordEncrypted != "" {
			encryptedAuthPassword, err := base64.RawStdEncoding.DecodeString(opts.AuthPasswordEncrypted)
			if err != nil {
				return nil, err
			}

			authPassword, err := key.Decrypt(encryptedAuthPassword, keying.ColumnAndJSONSelectorAndID("payload_content", "auth_password_encrypted", task.ID))
			if err != nil {
				return nil, err
			}

			opts.AuthPassword = string(authPassword)
		}
		if opts.AuthTokenEncrypted != "" {
			encryptedAuthToken, err := base64.RawStdEncoding.DecodeString(opts.AuthTokenEncrypted)
			if err != nil {
				return nil, err
			}

			authToken, err := key.Decrypt(encryptedAuthToken, keying.ColumnAndJSONSelectorAndID("payload_content", "auth_token_encrypted", task.ID))
			if err != nil {
				return nil, err
			}

			opts.AuthToken = string(authToken)
		}

		return &opts, nil
	}
	return nil, fmt.Errorf("Task type is %s, not Migrate Repo", task.Type.Name())
}

// ErrTaskDoesNotExist represents a "TaskDoesNotExist" kind of error.
type ErrTaskDoesNotExist struct {
	ID     int64
	RepoID int64
	Type   structs.TaskType
}

// IsErrTaskDoesNotExist checks if an error is a ErrTaskDoesNotExist.
func IsErrTaskDoesNotExist(err error) bool {
	_, ok := err.(ErrTaskDoesNotExist)
	return ok
}

func (err ErrTaskDoesNotExist) Error() string {
	return fmt.Sprintf("task does not exist [id: %d, repo_id: %d, type: %d]",
		err.ID, err.RepoID, err.Type)
}

func (err ErrTaskDoesNotExist) Unwrap() error {
	return util.ErrNotExist
}

// GetMigratingTask returns the migrating task by repo's id
func GetMigratingTask(ctx context.Context, repoID int64) (*Task, error) {
	task := Task{
		RepoID: repoID,
		Type:   structs.TaskTypeMigrateRepo,
	}
	has, err := db.GetEngine(ctx).Get(&task)
	if err != nil {
		return nil, err
	} else if !has {
		return nil, ErrTaskDoesNotExist{0, repoID, task.Type}
	}
	return &task, nil
}

// GetMigratingTaskByID returns the migrating task by repo's id
func GetMigratingTaskByID(ctx context.Context, id, doerID int64) (*Task, *migration.MigrateOptions, error) {
	task := Task{
		ID:     id,
		DoerID: doerID,
		Type:   structs.TaskTypeMigrateRepo,
	}
	has, err := db.GetEngine(ctx).Get(&task)
	if err != nil {
		return nil, nil, err
	} else if !has {
		return nil, nil, ErrTaskDoesNotExist{id, 0, task.Type}
	}

	var opts migration.MigrateOptions
	if err := json.Unmarshal([]byte(task.PayloadContent), &opts); err != nil {
		return nil, nil, err
	}
	return &task, &opts, nil
}

// CreateTask creates a task on database
func CreateTask(ctx context.Context, task *Task) error {
	return db.Insert(ctx, task)
}

// FinishMigrateTask updates database when migrate task finished
func FinishMigrateTask(ctx context.Context, task *Task) error {
	task.Status = structs.TaskStatusFinished
	task.EndTime = timeutil.TimeStampNow()

	// delete credentials when we're done, they're a liability.
	conf, err := task.MigrateConfig()
	if err != nil {
		return err
	}
	conf.AuthPassword = ""
	conf.AuthToken = ""
	conf.CloneAddr = util.SanitizeCredentialURLs(conf.CloneAddr)
	conf.AuthPasswordEncrypted = ""
	conf.AuthTokenEncrypted = ""
	conf.CloneAddrEncrypted = ""
	confBytes, err := json.Marshal(conf)
	if err != nil {
		return err
	}
	task.PayloadContent = string(confBytes)

	return task.UpdateColsIfClaimed(ctx, "status", "end_time", "payload_content")
}
