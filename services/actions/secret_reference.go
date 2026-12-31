// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/git"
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
	asked, refused := 0, map[string]int{}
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
			refused[sec.Level()]++
			return "", nil
		}
		r, err := session.Resolve(ctx, sec)
		recordResolution(context.WithoutCancel(ctx), task, sec, r.Version, err)
		if err != nil {
			msg = resolveFailure(asked, sec.Level(), err)
			return "", err
		}
		return r.Value, nil
	})
	secrets, err := getSecretsOfTask(rctx, task)
	if msg != "" {
		return nil, msg
	}
	if err == nil && len(refused) > 0 && task.LogLength == 0 {
		// the first line of the job's log; the runner's own first line (which task it received) gives way to it
		if err := appendTaskLog(context.WithoutCancel(ctx), task, NotReleasedNotice(refused["repo"], refused["project"], refused["org"])); err != nil {
			log.Error("write the notice of task %d: %v", task.ID, err)
		}
	}
	if err != nil {
		log.Error("secrets of task %d: %v", task.ID, err)
		return nil, "The secrets of the job could not be read."
	}
	return secrets, ""
}

// NotReleasedNotice is the line in the log of a job that got an empty value for secret references: so many of its
// repository, its project and its owner (an organization or a user). Like every line about a reference, it names
// none: a log can be public, now or later. It sends the reader to the table that shows the job's cells, which
// repository admins see.
func NotReleasedNotice(repo, project, owner int) string {
	var levels []string
	for _, l := range []struct {
		name string
		n    int
	}{{"repository", repo}, {"project", project}, {"owner", owner}} {
		if l.n > 0 {
			levels = append(levels, fmt.Sprintf("%s: %d", l.name, l.n))
		}
	}
	return fmt.Sprintf("Key vault secrets not released to this job: %d (%s). Their values are empty: they are not ticked for this job, "+
		"or the run is one that never gets them: of a mirror, of a pull request from a fork, of a ref that is no branch, tag or pull request, "+
		"or started with a job token or by someone who can't write the repository's code. "+
		`The job's unticked cells show in the repository's Settings > Actions > Secrets, "Key Vault access": `+
		"a repository admin ticks a repository secret, the repository's owner (an owner of its organization) a project or owner secret.",
		repo+project+owner, strings.Join(levels, ", "))
}

var levelNames = map[string]string{"repo": "a repository secret", "project": "a project secret", "org": "a secret of the repository's owner"}

// resolveFailure is the log line of a job whose reference of level could not be read: the n-th of those it asked for.
func resolveFailure(n int, level string, err error) string {
	return fmt.Sprintf("Key vault secret %d of this job, %s, could not be read: %v. "+
		`The job's ticked cells in the repository's Settings > Actions > Secrets, "Key Vault access", show the secrets it reads.`, n, levelNames[level], err)
}

// referenceRelease decides whether the secret references are released to the job of a task: a reference needs a tick
// (secret_model.ReferenceTick) for the job's workflow file and job ID in the run's repository, whatever the run's
// branch, tag or event is; a job of a reusable workflow follows the job that calls it. So whoever can write to the
// repository can run a ticked job with a workflow file of their own. The run itself must be one that gets them
// (runReleased).
type referenceRelease struct {
	task *actions_model.ActionTask
	job  *actions_model.ActionRunJob // the job that decides
	run  *bool                       // what runReleased answered
}

func (r *referenceRelease) released(ctx context.Context, sec *secret_model.Secret) (bool, error) {
	if r.run == nil {
		ok, err := r.runReleased(ctx)
		if err != nil {
			return false, err
		}
		r.run = &ok
	}
	if !*r.run {
		return false, nil
	}
	run := r.task.Job.Run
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

// runReleased tells if the run of the task is one that can get a reference: not in a mirror, not of a pull request
// from a fork (which an AGit one counts as), of a ref releasableRun accepts, and started (and, if the job was run
// again, restarted) by a user who can write the code of the repository now, so never with a job token. Only a
// schedule skips the last rule: no user starts it, and it runs the workflow file of the default branch.
func (r *referenceRelease) runReleased(ctx context.Context) (bool, error) {
	run := r.task.Job.Run
	if run.IsForkPullRequest || !releasableRun(run) {
		return false, nil
	}
	if err := run.LoadRepo(ctx); err != nil || run.Repo.IsMirror {
		return false, err
	}
	if run.ScheduleID == 0 {
		if ok, err := canWriteCode(ctx, run.Repo, run.TriggerUserID); err != nil || !ok {
			return false, err
		}
	}
	// a schedule's trigger user wasn't checked, so whoever ran it again is
	if id := r.task.Job.AttemptTriggerUserID; id != 0 && (id != run.TriggerUserID || run.ScheduleID != 0) {
		return canWriteCode(ctx, run.Repo, id)
	}
	return true, nil
}

// canWriteCode tells if the user userID, who is no job token and can sign in, can write the code of repo.
func canWriteCode(ctx context.Context, repo *repo_model.Repository, userID int64) (bool, error) {
	if userID == user_model.ActionsUserID {
		return false, nil
	}
	user, err := user_model.GetPossibleUserByID(ctx, userID)
	if err != nil {
		if user_model.IsErrUserNotExist(err) {
			return false, nil
		}
		return false, err
	}
	// an organization (it starts the runs of its deploy keys' pushes) has no sign-in to lose
	if !user.IsOrganization() && (!user.IsActive || user.ProhibitLogin) {
		return false, nil
	}
	perm, err := access_model.GetUserRepoPermission(ctx, repo, user)
	return err == nil && perm.CanWrite(unit.TypeCode), err
}

var pullHeadRef = regexp.MustCompile(`^refs/pull/[0-9]+/head$`)

// releasableRun tells if the ref of run is one whose runs can get a reference: a branch, a tag, or, in a run of an
// event of a pull request (the caller refuses one from a fork), its head or a commit (a review, a merged one that is
// closed).
func releasableRun(run *actions_model.ActionRun) bool {
	if ref := git.RefName(run.Ref); ref.IsBranch() || ref.IsTag() {
		return true
	}
	if _, err := git.NewIDFromString(run.Ref); run.PullRequestID == 0 || err != nil && !pullHeadRef.MatchString(run.Ref) {
		return false
	}
	switch run.TriggerEvent {
	case actions_module.GithubEventPullRequest, actions_module.GithubEventPullRequestTarget,
		actions_module.GithubEventPullRequestReview, actions_module.GithubEventPullRequestReviewComment:
		return true
	}
	return false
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
