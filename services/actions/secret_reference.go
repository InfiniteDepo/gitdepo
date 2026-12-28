// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	secret_model "forgejo.org/models/secret"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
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
	refused := false
	rctx := secret_model.WithResolver(ctx, func(_ context.Context, sec *secret_model.Secret) (string, error) {
		if msg != "" {
			return "", errSecretReference
		}
		if ok, err := release.released(ctx, sec); err != nil {
			log.Error("release of secret %d to task %d: %v", sec.ID, task.ID, err)
			msg = "The secrets of the job could not be read."
			return "", errSecretReference
		} else if !ok {
			refused = true
			return "", nil
		}
		r, err := session.Resolve(ctx, sec)
		recordResolution(context.WithoutCancel(ctx), task, sec, r.Version, err)
		if err != nil {
			msg = resolveFailure(task, sec, err)
			return "", err
		}
		return r.Value, nil
	})
	secrets, err := getSecretsOfTask(rctx, task)
	if msg != "" {
		return nil, msg
	}
	if err == nil && refused && task.LogLength == 0 {
		// the first line of the job's log; the runner's own first line (which task it received) gives way to it
		if err := appendTaskLog(context.WithoutCancel(ctx), task, NotReleasedNotice); err != nil {
			log.Error("write the notice of task %d: %v", task.ID, err)
		}
	}
	if err != nil {
		log.Error("secrets of task %d: %v", task.ID, err)
		return nil, "The secrets of the job could not be read."
	}
	return secrets, ""
}

// NotReleasedNotice is the line in the log of a job that got an empty value for a secret reference. It names no
// secret: the log may be public.
const NotReleasedNotice = "A secret that is read from a key vault was not released to this job, so its value is empty: " +
	"nobody ticked it for this job, or the workflow file changed since and has not reached a protected branch. " +
	"Ask a repository admin or an organization owner to tick it (again) in the repository's Settings > Actions > Secrets."

// resolveFailure is the log line of a job whose reference could not be read. It names the secret only in a private
// repository: everyone can read the log of a public one.
func resolveFailure(task *actions_model.ActionTask, sec *secret_model.Secret, err error) string {
	if task.Job.Run.Repo.IsPrivate {
		return fmt.Sprintf("The secret %s could not be read from Azure Key Vault: %v.", sec.Name, err)
	}
	return fmt.Sprintf("A secret could not be read from Azure Key Vault: %v.", err)
}

// referenceRelease decides whether the secret references are released to the job of a task. A reference needs a tick
// (secret_model.ReferenceTick) for the job's workflow file and job ID in the run's repository; a job of a reusable
// workflow follows the job that calls it. With one, a run on a protected branch, or of a tag whose commit a protected
// branch holds, gets it, and its workflow file is noted as one that reached a protected branch. Any other run gets it
// only if its workflow file is the one that was ticked or noted. A pull request from a fork never does.
type referenceRelease struct {
	task *actions_model.ActionTask

	loaded    bool
	job       *actions_model.ActionRunJob // the job that decides
	blob      string                      // the run's workflow file
	protected bool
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
	if err != nil || tick == nil {
		return false, err
	}
	if !r.loaded {
		if r.blob, r.protected, err = workflowStateOfRun(ctx, run); err != nil {
			return false, err
		}
		r.loaded = true
	}
	if r.blob == "" {
		return false, nil
	}
	if r.protected {
		return true, secret_model.SetTickProtectedBlob(ctx, tick, r.blob)
	}
	return r.blob == tick.TickedBlob || r.blob == tick.ProtectedBlob, nil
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

// workflowStateOfRun is runWorkflowState, a variable for tests without a git repository.
var workflowStateOfRun = runWorkflowState

// maxContainingBranches bounds the branches looked at for a tag's commit.
const maxContainingBranches = 2000

// runWorkflowState returns the git blob of the run's workflow file ("" if it can't be found) and whether the run is on
// a protected branch: its ref is a branch a branch protection rule of the repository, its project or its organization
// matches, or a tag whose commit is in such a branch as the branches are now.
func runWorkflowState(ctx context.Context, run *actions_model.ActionRun) (blob string, protected bool, err error) {
	if err := run.LoadRepo(ctx); err != nil {
		return "", false, err
	}
	gitRepo, err := gitrepo.OpenRepository(ctx, run.Repo)
	if err != nil {
		return "", false, err
	}
	defer gitRepo.Close()
	commit, err := gitRepo.GetCommit(run.GetWorkflowSourceCommit())
	if err != nil {
		return "", false, nil //nolint:nilerr // a commit that is gone: nothing is released
	}
	entry, err := commit.GetTreeEntryByPath(run.WorkflowPath())
	if err != nil {
		return "", false, nil //nolint:nilerr // as above
	}
	rules, err := git_model.FindProtectedBranchRulesForRepo(ctx, run.Repo)
	if err != nil {
		return "", false, err
	}
	ref := git.RefName(run.Ref)
	switch {
	case ref.IsBranch():
		protected = rules.GetFirstMatched(ref.BranchName()) != nil
	case ref.IsTag() && len(rules) > 0:
		gctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		stdout, _, gitErr := git.NewCommand(gctx, "for-each-ref", "--format=%(refname:strip=2)").
			AddOptionFormat("--count=%d", maxContainingBranches).AddOptionFormat("--contains=%s", run.CommitSHA).
			AddArguments("refs/heads").RunStdString(&git.RunOpts{Dir: gitRepo.Path})
		if gitErr != nil {
			log.Warn("branches that hold commit %s of repository %d: %v", run.CommitSHA, run.RepoID, gitErr)
			break // not protected
		}
		for name := range strings.SplitSeq(stdout, "\n") {
			if name != "" && rules.GetFirstMatched(name) != nil {
				protected = true
				break
			}
		}
	}
	return entry.ID.String(), protected, nil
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
