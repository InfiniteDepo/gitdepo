// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repobundle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	audit_model "forgejo.org/models/audit"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/log"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/timeutil"
)

// OffClusterStore is the off-cluster copy of the bundles, nil unless [backups_offcluster] is on.
var OffClusterStore = func() *storage.AzureBlobStorage { return storage.BackupsOffCluster }

var copyQueue *queue.WorkerPoolQueue[int64]

// Init starts the queue that copies new bundles off-cluster.
func Init() error {
	if OffClusterStore() == nil {
		return nil
	}
	copyQueue = queue.CreateUniqueQueue(graceful.GetManager().ShutdownContext(), "repo_bundle_offcluster", handleCopies)
	if copyQueue == nil {
		return errors.New("unable to create the repo_bundle_offcluster queue")
	}
	go graceful.GetManager().RunWithCancel(copyQueue)
	return nil
}

// queueCopy asks for the off-cluster copy of a bundle with a file; the hourly run queues again what is still missing.
func queueCopy(b *repo_model.RepoBundle) {
	if copyQueue == nil || b.Path == "" {
		return
	}
	if err := copyQueue.Push(b.ID); err != nil && !errors.Is(err, queue.ErrAlreadyInQueue) {
		log.Error("Queue the off-cluster copy of bundle %d: %v", b.ID, err)
	}
}

// queueMissingCopies queues every bundle without an off-cluster copy (new ones, and the ones whose copy failed).
func queueMissingCopies(ctx context.Context) error {
	if copyQueue == nil {
		return nil
	}
	bundles, err := repo_model.FindRepoBundlesToCopy(ctx, 1000)
	for _, b := range bundles {
		queueCopy(b)
	}
	return err
}

func handleCopies(ids ...int64) (unhandled []int64) {
	ctx := audit_model.WithSystem(graceful.GetManager().ShutdownContext(), "repo_bundle_offcluster")
	for _, id := range ids {
		if busy, err := CopyOffCluster(ctx, id); busy {
			unhandled = append(unhandled, id) // another instance copies it: the queue tries again after its delay
		} else if err != nil && !errors.As(err, new(copyFailure)) {
			log.Error("Off-cluster copy of bundle %d: %v", id, err) // the hourly run queues it again
		}
	}
	return unhandled
}

// copyFailure is a failed copy: a short reason code, stored and shown, and its details, which are only logged
// (storage errors name the account, container and path, credential errors the identity).
type copyFailure struct{ reason, text string }

func (e copyFailure) Error() string { return e.reason + ": " + e.text }

// CopyOffCluster copies one bundle's file to the off-cluster store, unless another instance holds it (busy) or it is
// copied already. The file is checked against its checksum before and while it is sent, and the copy is held by an
// immutability policy until the off-cluster retention ends. A failure is recorded on the row and in the audit log.
func CopyOffCluster(ctx context.Context, id int64) (busy bool, err error) {
	off := OffClusterStore()
	if off == nil {
		return false, nil
	}
	ok, held, release, err := globallock.TryLock(ctx, fmt.Sprintf("repo_bundle_offcluster_%d", id))
	if err != nil || !ok {
		return true, err
	}
	defer release()
	b, err := repo_model.GetRepoBundle(held, id)
	if err != nil || b.Path == "" || b.OffClusterUnix != 0 {
		return false, err
	}
	until, err := copyFile(held, off, b)
	if err != nil {
		var failure copyFailure
		if !errors.As(err, &failure) {
			return false, err // the database or the lock failed: nothing to record, the next run tries again
		}
		log.Warn("Off-cluster copy of bundle %d failed (%s): %s", b.ID, failure.reason, failure.text)
		if err := repo_model.SetRepoBundleCopyFailed(held, b.ID, failure.reason); err != nil {
			return false, err
		}
		audit_model.RecordActivity(held, audit_model.Event{
			Action: "repo.bundle.offcluster_copy_failed", Result: audit_model.ResultFailure, RepoID: b.RepoID,
			TargetType: "repo", TargetID: b.RepoID, TargetName: b.RepoName,
			Data: map[string]any{"bundle_id": b.ID, "attempts": b.OffClusterAttempts + 1, "reason": failure.reason},
		})
		return false, failure
	}
	return false, repo_model.SetRepoBundleCopied(held, b.ID, timeutil.TimeStampNow(), until)
}

func copyFile(ctx context.Context, off *storage.AzureBlobStorage, b *repo_model.RepoBundle) (timeutil.TimeStamp, error) {
	if err := checkLocal(b); err != nil {
		return 0, err
	}
	obj, err := Store().Open(b.Path)
	if err != nil {
		return 0, copyFailure{"local", err.Error()}
	}
	defer obj.Close()
	h := sha256.New()
	if _, err := off.Save(b.Path, io.TeeReader(obj, h), b.Size); err != nil {
		return 0, copyFailure{"upload", err.Error()}
	}
	if hex.EncodeToString(h.Sum(nil)) != b.SHA256 {
		// the copy that was sent is wrong; with versioning a later copy is a new version of the blob
		return 0, copyFailure{"checksum", "the local file changed while it was sent"}
	}
	keep := b.CreatedUnix.AddDuration(time.Duration(setting.Backups.OffCluster.RetentionWeeks) * 7 * 24 * time.Hour)
	until, err := off.RetainUntil(ctx, b.Path, keep.AsTime())
	if err != nil {
		return 0, copyFailure{"retention", err.Error()}
	}
	return max(keep, timeutil.TimeStamp(until.Unix())), nil
}

// checkLocal reads the local file once, so a damaged one is never sent.
func checkLocal(b *repo_model.RepoBundle) error {
	obj, err := Store().Open(b.Path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return copyFailure{"local", "the local file is gone"}
		}
		return copyFailure{"local", err.Error()}
	}
	defer obj.Close()
	h := sha256.New()
	if n, err := io.Copy(h, obj); err != nil {
		return copyFailure{"local", err.Error()}
	} else if n != b.Size || hex.EncodeToString(h.Sum(nil)) != b.SHA256 {
		return copyFailure{"checksum", "the local file doesn't match its checksum"}
	}
	return nil
}

// deleteExpiredOffCluster deletes the off-cluster copies (and then the rows) of the chains whose local files are gone
// and whose copies are past the off-cluster retention and their immutability.
func deleteExpiredOffCluster(ctx context.Context) error {
	off := OffClusterStore()
	if off == nil {
		return nil
	}
	now := timeutil.TimeStampNow()
	cutoff := now.AddDuration(-time.Duration(setting.Backups.OffCluster.RetentionWeeks) * 7 * 24 * time.Hour)
	fulls, err := repo_model.FindExpiredOffClusterChains(ctx, cutoff, now)
	if err != nil {
		return err
	}
	for _, full := range fulls {
		if err := deleteChainFiles(ctx, full, off); err != nil {
			return err
		}
		if err := repo_model.DeleteRepoBundleChain(ctx, full.ID); err != nil {
			return err
		}
	}
	return nil
}
