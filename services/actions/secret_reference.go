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
	release := &referenceRelease{task: task}
	var msg string
	asked, refused := 0, 0
	rctx := secret_model.WithResolver(ctx, func(_ context.Context, sec *secret_model.Secret) (string, error) {
		if msg != "" {
			return "", errSecretReference
		}
		asked++
		if ok, err := release.released(ctx, sec); err != nil {
			log.Error("release of secret %d to task %d: %v", sec.ID, task.ID, err)
			msg = "The secrets of the job could not be read."
			return "", errSecretReference
		} else if !ok {
			refused++
			return "", nil
		}
		r, err := session.Resolve(ctx, sec)
		recordResolution(context.WithoutCancel(ctx), task, sec, r.Version, err)
		if err != nil {
			msg = resolveFailure(asked, err)
			return "", err
		}
		return r.Value, nil
	})
	secrets, err := getSecretsOfTask(rctx, task)
	if msg != "" {
		return nil, msg
	}
	if err == nil && refused > 0 && task.LogLength == 0 {
		// the first line of the job's log; the runner's own first line (which task it received) gives way to it
		if err := appendTaskLog(context.WithoutCancel(ctx), task, NotReleasedNotice(refused)); err != nil {
			log.Error("write the notice of task %d: %v", task.ID, err)
		}
	}
	if err != nil {
		log.Error("secrets of task %d: %v", task.ID, err)
		return nil, "The secrets of the job could not be read."
	}
	return secrets, ""
}

// NotReleasedNotice is the line in the log of a job that got an empty value for n secret references. Like every line
// about a reference, it names none: a log can be public, now or later. The audit log has the names.
func NotReleasedNotice(n int) string {
	return fmt.Sprintf("Key vault secrets not released to this job: %d. Their values are empty, because nobody ticked them for this job. "+
		"Ask a repository admin or an organization owner to tick them in the repository's Settings > Actions > Secrets.", n)
}

// resolveFailure is the log line of a job whose reference could not be read: the n-th of those it asked for.
func resolveFailure(n int, err error) string {
	return fmt.Sprintf("Key vault secret %d of this job could not be read: %v. The audit log names it.", n, err)
}

// referenceRelease decides whether the secret references are released to the job of a task: a reference needs a tick
// (secret_model.ReferenceTick) for the job's workflow file and job ID in the run's repository, whatever the run's
// branch, tag or event is; a job of a reusable workflow follows the job that calls it. So whoever can write to the
// repository can run a ticked job with a workflow file of their own. A pull request from a fork never gets one.
type referenceRelease struct {
	task *actions_model.ActionTask
	job  *actions_model.ActionRunJob // the job that decides
}

func (r *referenceRelease) released(ctx context.Context, sec *secret_model.Secret) (bool, error) {
	run := r.task.Job.Run
	if run.IsForkPullRequest {
		return false, nil
	}
	if r.job == nil {
		job, err := callerJob(ctx, r.task.Job)
		if err != nil {
			return false, err
		}
		r.job = job
	}
	tick, err := secret_model.GetTick(ctx, run.RepoID, run.WorkflowPath(), string(r.job.JobID), sec.ID)
	return tick != nil, err
}

// callerJob returns the job of the run's own workflow file that job belongs to: itself, or the job that calls the
// reusable workflow it is in.
func callerJob(ctx context.Context, job *actions_model.ActionRunJob) (*actions_model.ActionRunJob, error) {
	for range 16 {
		inner, err := job.IsWorkflowCallInnerJob()
		if err != nil || !inner {
			return job, err
		}
		if err := job.LoadRun(ctx); err != nil {
			return nil, err
		}
		if job, err = job.Run.FindOuterWorkflowCall(ctx, job); err != nil {
			return nil, err
		}
	}
	return nil, errors.New("workflow calls are nested too deep")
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
		if err := appendTaskLog(ctx, task, msg); err != nil {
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

// appendTaskLog writes msg as the next line of the log of the task.
func appendTaskLog(ctx context.Context, task *actions_model.ActionTask, msg string) error {
	ns, err := actions_module.WriteLogs(ctx, task.LogFilename, task.LogSize, []*runnerv1.LogRow{{Time: timestamppb.Now(), Content: msg}})
	if err != nil {
		return err
	}
	task.LogLength++
	for _, n := range ns {
		task.LogIndexes = append(task.LogIndexes, task.LogSize)
		task.LogSize += int64(n)
	}
	return actions_model.UpdateTask(ctx, task, "log_indexes", "log_length", "log_size")
}
