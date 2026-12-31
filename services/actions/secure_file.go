// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	actions_model "forgejo.org/models/actions"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/modules/log"
	"forgejo.org/modules/util"
	"forgejo.org/services/externalsecret"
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
	if errors.Is(err, util.ErrNotExist) {
		return referenceFileForTask(ctx, task, name)
	} else if err != nil {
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

// ErrReferenceNotReleased is the refusal of a secret reference of the type file or ssh_key to a job it is not ticked
// for (referenceRelease).
var ErrReferenceNotReleased = errors.New("this secret reference is not released to this job: ask a repository admin or an organization owner to tick it")

// referenceFileForTask returns the value of the secret reference name of the type file or ssh_key (the repository's
// wins over its project's and its owner's) as a secure file, read from the store now and under the rule of every
// reference: it must be released to the job (ErrReferenceNotReleased). A failure of the store is an
// *externalsecret.Error.
func referenceFileForTask(ctx context.Context, task *actions_model.ActionTask, name string) (*actions_model.ActionSecureFile, []byte, error) {
	refs, err := secret_model.FindReferencesForRepo(ctx, task.Job.Run.Repo)
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(refs, func(s *secret_model.Secret) bool {
		return s.EnvironmentID == 0 && s.Reference.IsFile() && s.Name == strings.ToUpper(name)
	})
	if i < 0 {
		return nil, nil, util.ErrNotExist
	}
	sec := refs[i]
	if ok, err := (&referenceRelease{task: task}).released(ctx, sec); err != nil {
		return nil, nil, err
	} else if !ok {
		return nil, nil, ErrReferenceNotReleased
	}
	done, err := referenceDownload(ctx, task.ID, sec.ID)
	if err != nil {
		return nil, nil, err
	}
	var r externalsecret.Resolved
	func() {
		defer func() { done(externalsecret.NotAsked(err)) }() // also when the lookup panics
		r, err = externalsecret.NewSession().Resolve(ctx, sec)
	}()
	recordResolution(context.WithoutCancel(ctx), task, sec, r.Version, err)
	if err != nil {
		return nil, nil, err
	}
	content := r.Value
	if sec.Reference.Type == secret_model.TypeSSHKey { // ssh refuses a key without its last line break
		content = strings.TrimRight(strings.ReplaceAll(content, "\r\n", "\n"), "\n") + "\n"
	}
	sum := sha256.Sum256([]byte(content))
	return &actions_model.ActionSecureFile{Name: sec.Name, SHA256: hex.EncodeToString(sum[:])}, []byte(content), nil
}

// MaxReferenceDownloadsPerTask is how often one task reads one secret reference of the type file or ssh_key from its
// store (on this instance). With one such lookup at a time per task, a job can't keep the lookups of its owner
// (externalsecret.MaxConcurrentPerOwner) to itself. The value is not kept: every download reads the store.
var MaxReferenceDownloadsPerTask = 5

// ErrTooManyReferenceDownloads is the refusal of one more download than MaxReferenceDownloadsPerTask.
var ErrTooManyReferenceDownloads = errors.New("this job has downloaded this key vault secret too often: keep the file instead of downloading it again")

type taskDownloads struct {
	busy   chan struct{} // holds one item while a lookup of the task runs
	counts map[int64]int // lookups so far, by secret ID
	used   time.Time
}

var (
	referenceDownloadsMu sync.Mutex
	referenceDownloads   = map[int64]*taskDownloads{}
)

// referenceDownloadsIdle is how long the count of a task is kept after its last download.
const referenceDownloadsIdle = 24 * time.Hour

// referenceDownload waits until no other lookup of the task runs, or ctx is done, and then counts one more lookup of
// the reference secretID for the task (ErrTooManyReferenceDownloads past the limit); done ends the lookup, and takes
// it off the count again if refund (it failed before the store was asked).
func referenceDownload(ctx context.Context, taskID, secretID int64) (done func(refund bool), err error) {
	referenceDownloadsMu.Lock()
	now := time.Now()
	d := referenceDownloads[taskID]
	if d == nil {
		for id, old := range referenceDownloads { // tasks that ended long ago
			if now.Sub(old.used) > referenceDownloadsIdle {
				delete(referenceDownloads, id)
			}
		}
		d = &taskDownloads{busy: make(chan struct{}, 1), counts: map[int64]int{}}
		referenceDownloads[taskID] = d
	}
	d.used = now
	full := d.counts[secretID] >= MaxReferenceDownloadsPerTask
	referenceDownloadsMu.Unlock()
	if full { // no need to wait to be refused
		return nil, ErrTooManyReferenceDownloads
	}
	select {
	case d.busy <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	referenceDownloadsMu.Lock()
	defer referenceDownloadsMu.Unlock()
	if d.counts[secretID] >= MaxReferenceDownloadsPerTask { // the lookups it waited for used the count up
		<-d.busy
		return nil, ErrTooManyReferenceDownloads
	}
	d.counts[secretID]++
	return func(refund bool) {
		if refund {
			referenceDownloadsMu.Lock()
			d.counts[secretID]--
			referenceDownloadsMu.Unlock()
		}
		<-d.busy
	}, nil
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
