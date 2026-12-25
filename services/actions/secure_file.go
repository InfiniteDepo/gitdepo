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
)

// ErrNoSecureFiles is the refusal of a secure file to a task that gets none.
var ErrNoSecureFiles = errors.New("this job gets no secure files")

// SecureFilesJob reports whether the job can get the secure files of its repository and its owner: as with secrets,
// a job of a pull request from a fork gets none, and neither does a job of a reusable workflow (whose caller names the
// secrets it passes; secure files are not passed yet). job must have its run loaded.
func SecureFilesJob(job *actions_model.ActionRunJob) (bool, error) {
	if isForkRun(job.Run) {
		return false, nil
	}
	inner, err := job.IsWorkflowCallInnerJob()
	if err != nil {
		return false, err
	}
	return !inner, nil
}

// GetSecureFileForTask returns the secure file name, with its content, for task, which must be running and get secure
// files (SecureFilesJob); a repository's own file wins over its owner's. It records the download, and refuses the file
// if that fails.
func GetSecureFileForTask(ctx context.Context, task *actions_model.ActionTask, name string) (*actions_model.ActionSecureFile, []byte, error) {
	if task.Status != actions_model.StatusRunning {
		return nil, nil, ErrNoSecureFiles
	}
	if err := task.LoadAttributes(ctx); err != nil {
		return nil, nil, err
	}
	if ok, err := SecureFilesJob(task.Job); err != nil {
		return nil, nil, err
	} else if !ok {
		return nil, nil, ErrNoSecureFiles
	}
	if err := task.Job.Run.LoadRepo(ctx); err != nil {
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
	if err := actions_model.RecordSecureFileDownload(ctx, f, task); err != nil {
		return nil, nil, err
	}
	return f, content, nil
}

// withSecureFileMasks adds the content of the job's maskable secure files to secrets, so that the runner masks them
// like the secrets.
func withSecureFileMasks(ctx context.Context, job *actions_model.ActionRunJob, secrets map[string]string) error {
	if ok, err := SecureFilesJob(job); err != nil || !ok {
		return err
	}
	if err := job.Run.LoadRepo(ctx); err != nil {
		return err
	}
	masks, err := actions_model.SecureFileMasks(ctx, job.Run.Repo)
	if err != nil {
		log.Error("SecureFileMasks of repo %d: %v", job.Run.RepoID, err)
		return fmt.Errorf("failure to fetch secure files")
	}
	maps.Copy(secrets, masks)
	return nil
}
