// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package backup

import (
	"context"
	"errors"

	audit_model "forgejo.org/models/audit"
	backup_model "forgejo.org/models/backup"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/log"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
)

var runQueue *queue.WorkerPoolQueue[int64]

// Init starts the queue the policy runs go through, so they are spread over the instances and its workers.
func Init() error {
	if !setting.Backups.Enabled {
		return nil
	}
	runQueue = queue.CreateUniqueQueue(graceful.GetManager().ShutdownContext(), "backup_policy", handleRuns)
	if runQueue == nil {
		return errors.New("unable to create the backup_policy queue")
	}
	go graceful.GetManager().RunWithCancel(runQueue)
	return nil
}

func handleRuns(ids ...int64) []int64 {
	ctx := audit_model.WithSystem(graceful.GetManager().ShutdownContext(), "backup_policy")
	var unhandled []int64
	for _, id := range ids {
		if _, err := Run(ctx, id, TriggerSchedule); errors.Is(err, ErrInterrupted) {
			unhandled = append(unhandled, id) // the queue keeps it, so the scheduled run isn't lost until the next tick
		} else if errors.Is(err, ErrRunning) {
			log.Warn("Backup policy %d is still running: its scheduled run is skipped", id)
		} else if err != nil {
			log.Error("Backup policy %d: %v", id, err)
		}
	}
	return unhandled
}

// StartRun queues a run of a policy.
var StartRun = func(policyID int64) error {
	if runQueue == nil {
		return errors.New("backups are not enabled")
	}
	if err := runQueue.Push(policyID); err != nil && !errors.Is(err, queue.ErrAlreadyInQueue) {
		return err
	}
	return nil
}

// StartDue queues the runs of the policies whose time has come (cron task backup_policies). Each policy's next run
// is moved to the next time of its schedule first, by one instance only; a tick missed while gitdepo was down gives
// one run.
func StartDue(ctx context.Context) error {
	now := timeutil.TimeStampNow()
	if err := interruptStaleRuns(ctx, now); err != nil {
		return err
	}
	policies, err := backup_model.FindDuePolicies(ctx, now)
	if err != nil {
		return err
	}
	for _, p := range policies {
		next, err := nextRun(p.Schedule, now)
		if err != nil {
			log.Error("Backup policy %s: %v", p.Name, err)
			continue
		}
		if claimed, err := backup_model.ClaimScheduledRun(ctx, p.ID, p.NextRunUnix, next); err != nil {
			return err
		} else if claimed {
			if err := StartRun(p.ID); err != nil {
				log.Error("Backup policy %s: queue its run: %v", p.Name, err)
			}
		}
	}
	return nil
}

// interruptStaleRuns finishes the runs left marked running by an instance that stopped during the run, also of
// policies that never run again (disabled): a run whose policy's lock is free isn't running.
func interruptStaleRuns(ctx context.Context, now timeutil.TimeStamp) error {
	ids, err := backup_model.FindPoliciesWithRunningRuns(ctx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		ok, held, release, err := globallock.TryLock(ctx, lockKey(id))
		if err != nil {
			return err
		}
		if ok {
			err = backup_model.InterruptRuns(held, id, now)
			release()
			if err != nil {
				return err
			}
		}
	}
	return nil
}
