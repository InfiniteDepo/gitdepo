// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"
	"fmt"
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

// errResolveBudgetUsed is a pick rolled back because the job has secret references and the request's ResolveBudget
// is used up: the job stays waiting.
var errResolveBudgetUsed = errors.New("the time to resolve secret references is used up")

func init() {
	externalsecret.SignAssertion = func(claims map[string]any) (string, error) {
		keys, err := IDTokenKeys()
		if err != nil {
			return "", err
		}
		return keys.Signing(time.Now()).JWT(jwt.MapClaims(claims))
	}
}

// ResolveBudget bounds the time the secret references of one fetch request take to resolve, together: the runner
// gives up on a fetch after 30 s. Past it, the remaining references fail as timed out.
var ResolveBudget = 20 * time.Second

type resolveDeadlineKey struct{}

// WithResolveDeadline starts the ResolveBudget of a fetch request: every task it picks or recovers shares it.
func WithResolveDeadline(ctx context.Context) context.Context {
	if _, ok := ctx.Value(resolveDeadlineKey{}).(time.Time); ok {
		return ctx
	}
	return context.WithValue(ctx, resolveDeadlineKey{}, time.Now().Add(ResolveBudget))
}

// ResolveDeadlinePassed tells whether the budget WithResolveDeadline started is used up: a fetch request then picks
// no more jobs, and tells the runner to ask again (a job with references may have been left waiting).
func ResolveDeadlinePassed(ctx context.Context) bool {
	d, ok := ctx.Value(resolveDeadlineKey{}).(time.Time)
	return ok && !time.Now().Before(d)
}

// resolveSecretReferences returns the secrets of task with the values of their references. It runs after the
// transaction that picked the task (which only noted that it has references, secret_model.WithPendingReferences), so
// no lock is held while a store answers, and it computes the secrets again from the start, so that a reusable
// workflow's secrets: mapping is evaluated on the real values. Only the references the jobs name are resolved
// (WithReferencedNames in getSecretsOfJob), each at most once, and every resolution is recorded, never its value. On a
// failure it returns the text for the job log.
func resolveSecretReferences(ctx context.Context, task *actions_model.ActionTask) (map[string]string, string) {
	session := externalsecret.NewSession()
	session.Deadline, _ = WithResolveDeadline(ctx).Value(resolveDeadlineKey{}).(time.Time)
	var msg string
	rctx := secret_model.WithResolver(ctx, func(_ context.Context, sec *secret_model.Secret) (string, error) {
		if msg != "" {
			return "", errSecretReference
		}
		r, err := session.Resolve(ctx, sec)
		recordResolution(context.WithoutCancel(ctx), task, sec, r.Version, err)
		if err != nil {
			msg = fmt.Sprintf("The secret %s could not be read from Azure Key Vault: %v.", sec.Name, err)
			return "", err
		}
		return r.Value, nil
	})
	secrets, err := getSecretsOfTask(rctx, task)
	if msg != "" {
		return nil, msg
	}
	if err != nil {
		log.Error("secrets of task %d: %v", task.ID, err)
		return nil, "The secrets of the job could not be read."
	}
	return secrets, ""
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

// failTaskForSecret writes msg to the log of the task, which no runner got, and stops it as failed. It runs even when
// the runner gave up on the request, or the task would stay running with no runner.
func failTaskForSecret(ctx context.Context, task *actions_model.ActionTask, msg string) error {
	ctx = context.WithoutCancel(ctx)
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
