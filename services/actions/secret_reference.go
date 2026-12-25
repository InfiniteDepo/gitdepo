// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	secret_model "forgejo.org/models/secret"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/log"
	"forgejo.org/services/externalsecret"

	runnerv1 "code.forgejo.org/forgejo/actions-proto/runner/v1"
	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// errSecretReference is a pick whose job failed because a secret reference could not be resolved: the runner gets
// the next job.
var errSecretReference = errors.New("a secret reference of the job could not be resolved")

func init() {
	externalsecret.SignAssertion = func(claims map[string]any) (string, error) {
		keys, err := IDTokenKeys()
		if err != nil {
			return "", err
		}
		return keys.Signing(time.Now()).JWT(jwt.MapClaims(claims))
	}
}

// resolveSecretReferences replaces the placeholders of references in the secrets of task (secret_model.
// WithPendingReferences) with their values; it runs after the transaction that picked the task, so no lock is held
// while a store answers. A reference the job's payload doesn't name (when it names its secrets only) is dropped
// unresolved. Every resolution is recorded, never its value. It returns the text for the job log on a failure.
func resolveSecretReferences(ctx context.Context, task *actions_model.ActionTask, secrets map[string]string, pending *secret_model.PendingReferences) string {
	job := jobOfTask(task)
	names, dynamic, err := actions_module.ReferencedSecrets(job.WorkflowPayload)
	byName := err == nil && !dynamic
	session := externalsecret.NewSession()
	for name, value := range secrets {
		found := pending.In(value)
		if len(found) == 0 {
			continue
		}
		if byName && !slices.Contains(names, strings.ToUpper(name)) {
			delete(secrets, name)
			continue
		}
		for ph, sec := range found {
			r, err := session.Resolve(ctx, sec)
			recordResolution(ctx, task, sec, r.Version, err)
			if err != nil {
				return fmt.Sprintf("The secret %s could not be read from Azure Key Vault: %v.", sec.Name, err)
			}
			value = strings.ReplaceAll(value, ph, r.Value)
		}
		secrets[name] = value
	}
	return ""
}

func recordResolution(ctx context.Context, task *actions_model.ActionTask, sec *secret_model.Secret, version string, err error) {
	data := sec.Reference.AuditData()
	data["run_id"], data["job_id"], data["task_id"] = task.Job.RunID, task.JobID, task.ID
	result := audit_model.ResultSuccess
	if err != nil {
		result, data["reason"] = audit_model.ResultFailure, externalsecret.Reason(err)
	} else if version != "" {
		data["version"] = version
	}
	repo := task.Job.Run.Repo
	audit_model.RecordActivity(ctx, audit_model.Event{
		Action: "activity.actions_secret.resolved", Result: result, OwnerID: repo.OwnerID, GroupID: repo.GroupID, RepoID: repo.ID,
		TargetType: "actions_secret", TargetID: sec.ID, TargetName: sec.Name, Data: data,
	})
}

// failTaskForSecret writes msg to the log of the task, which no runner got, and stops it as failed.
func failTaskForSecret(ctx context.Context, task *actions_model.ActionTask, msg string) error {
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		ns, err := actions_module.WriteLogs(ctx, task.LogFilename, task.LogSize, []*runnerv1.LogRow{{Time: timestamppb.Now(), Content: msg}})
		if err != nil {
			return err
		}
		task.LogLength++
		for _, n := range ns {
			task.LogIndexes = append(task.LogIndexes, task.LogSize)
			task.LogSize += int64(n)
		}
		if err := actions_model.UpdateTask(ctx, task, "log_indexes", "log_length", "log_size"); err != nil {
			return err
		}
		return StopTask(ctx, task.ID, actions_model.StatusFailure)
	}); err != nil {
		return err
	}
	if err := TransferLogsAndUpdateLogInStorage(ctx, task); err != nil {
		log.Warn("transfer the log of task %d: %v", task.ID, err)
	}
	if job, err := actions_model.GetRunJobByID(ctx, task.JobID); err == nil {
		CreateCommitStatus(ctx, job)
	}
	return nil
}
