// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"
	"fmt"
	"maps"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/modules/log"
	"forgejo.org/modules/util"
)

// ErrNoSecureFiles is the refusal of a secure file to a task that gets none.
var ErrNoSecureFiles = errors.New("this job gets no secure files")

// SecureFilesJob reports whether the job of task can get the secure files of its repository and its owner: as with
// secrets, a job of a pull request from a fork gets none, and neither does a job of a reusable workflow (whose caller
// names the secrets it passes; secure files are not passed yet), nor one whose `permissions:` don't grant
// `secure-files`. job must have its run loaded.
func SecureFilesJob(task *actions_model.ActionTask, job *actions_model.ActionRunJob) (bool, error) {
	if isForkRun(job.Run) || !task.MayReadSecureFiles() {
		return false, nil
	}
	inner, err := job.IsWorkflowCallInnerJob()
	if err != nil {
		return false, err
	}
	return !inner, nil
}

// GetSecureFileForTask returns the secure file name, with its content, for task, which must be running and get secure
// files (SecureFilesJob); a repository's own file wins over its owner's. It records the download.
func GetSecureFileForTask(ctx context.Context, task *actions_model.ActionTask, name string) (*actions_model.ActionSecureFile, []byte, error) {
	if task.Status != actions_model.StatusRunning {
		return nil, nil, ErrNoSecureFiles
	}
	// a task whose job, run or repository is gone (deleted, trashed) gets none
	if err := task.LoadAttributes(ctx); errors.Is(err, util.ErrNotExist) {
		return nil, nil, ErrNoSecureFiles
	} else if err != nil {
		return nil, nil, err
	}
	if ok, err := SecureFilesJob(task, task.Job); err != nil {
		return nil, nil, err
	} else if !ok {
		return nil, nil, ErrNoSecureFiles
	}
	if err := task.Job.Run.LoadRepo(ctx); errors.Is(err, util.ErrNotExist) {
		return nil, nil, ErrNoSecureFiles
	} else if err != nil {
		return nil, nil, err
	}
	f, err := actions_model.GetSecureFileForRepo(ctx, task.Job.Run.Repo, name)
	if err != nil {
		return nil, nil, err
	}
	content, err := f.Content()
	if err != nil {
		return nil, nil, err
	}
	if err := actions_model.RecordSecureFileDownload(ctx, task.Job.Run.Repo, f, task); err != nil {
		return nil, nil, err
	}
	return f, content, nil
}

// withSecureFileMasks adds the content of the maskable secure files of the job of task to secrets, so that the runner
// masks them like the secrets, and records it (the job can read them from the secrets context).
func withSecureFileMasks(ctx context.Context, task *actions_model.ActionTask, job *actions_model.ActionRunJob, secrets map[string]string) error {
	if ok, err := SecureFilesJob(task, job); err != nil || !ok {
		return err
	}
	if err := job.Run.LoadRepo(ctx); err != nil {
		return err
	}
	masks, ids, skipped, err := actions_model.SecureFileMasks(ctx, job.Run.Repo)
	if err != nil {
		log.Error("SecureFileMasks of repo %d: %v", job.Run.RepoID, err)
		return errors.New("failure to fetch secure files")
	}
	if len(skipped) > 0 {
		log.Warn("Task %d: secure files %v are not masked, over the budget of %d bytes", task.ID, skipped, actions_model.SecureFileMaskBudget)
	}
	if len(ids) == 0 && len(skipped) == 0 {
		return nil
	}
	if err := actions_model.RecordSecureFileMasks(ctx, task, ids, skipped); err != nil {
		return fmt.Errorf("RecordSecureFileMasks: %w", err)
	}
	maps.Copy(secrets, masks)
	return nil
}
