// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	perm_model "forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/test"
	"forgejo.org/services/externalsecret"
	"forgejo.org/services/externalsecret/externalsecrettest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSecretReferences(t *testing.T) {
	defer unittest.OverrideFixtures("services/actions/TestGetSecretsOfJob")()
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	fake := externalsecrettest.New(t)
	fake.Set("db-password", "", "hunter2")

	const vault = "https://kv1.vault.azure.net"
	c := &secret_model.AzureConnection{Name: "prod", Cloud: "public", TenantID: "t", ClientID: "c", Vaults: []string{vault}}
	require.NoError(t, externalsecret.SaveConnection(ctx, c, "s3cret", false))
	g := &secret_model.ReferenceGrant{ConnectionID: c.ID, Vault: vault, SecretPattern: "db-*", OwnerID: 2}
	require.NoError(t, secret_model.InsertGrant(ctx, g))
	ref, err := secret_model.InsertSecretReference(ctx, 2, 0, 0, 0, "DB", &secret_model.Reference{
		Provider: secret_model.ProviderAzureKeyVault, ConnectionID: c.ID, Vault: vault, Name: "db-password",
	})
	require.NoError(t, err)
	_, err = secret_model.InsertEncryptedSecret(ctx, 2, 0, 0, "secret_1", "the sky is blue")
	require.NoError(t, err)

	_, err = secret_model.InsertSecretReference(ctx, 2, 0, 0, 0, "DB_JSON", &secret_model.Reference{
		Provider: secret_model.ProviderAzureKeyVault, ConnectionID: c.ID, Vault: vault, Name: "db-json",
	})
	require.NoError(t, err)
	fake.Set("db-json", "", `{"user":"alice"}`)

	// the fixture runs have no ref: they are runs of a branch
	_, err = db.GetEngine(ctx).Exec("UPDATE action_run SET ref = 'refs/heads/main' WHERE repo_id = 63 AND (ref IS NULL OR ref = '')")
	require.NoError(t, err)
	// the fixture repository has no code, and none of its runs names who started it: the repository's owner did
	require.NoError(t, db.Insert(ctx, &repo_model.RepoUnit{RepoID: 63, Type: unit.TypeCode}))
	_, err = db.GetEngine(ctx).Exec("UPDATE action_run SET trigger_user_id = 2 WHERE repo_id = 63")
	require.NoError(t, err)

	// tick ticks secret for the workflow file of the fixture runs and a job without an ID (jobs 600 and 611)
	tick := func(t *testing.T, secretID int64) *secret_model.ReferenceTick {
		tk := &secret_model.ReferenceTick{RepoID: 63, WorkflowPath: ".forgejo/workflows/running.yaml", SecretID: secretID, TickedBy: 2}
		require.NoError(t, db.Insert(ctx, tk))
		return tk
	}

	t.Run("Fork pull request gets nothing", func(t *testing.T) {
		pctx, pending := secret_model.WithPendingReferences(ctx)
		secrets, err := getSecretsOfJob(pctx, unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: 604}))
		require.NoError(t, err)
		assert.Empty(t, secrets)
		assert.False(t, pending.Found())
	})

	// taskOf returns a task of job 600 (a push run of repository 63, owned by user 2) with payload, after checking
	// that the pick transaction only notes the references, without a value
	taskOf := func(t *testing.T, payload string) *actions_model.ActionTask {
		job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: 600})
		require.NoError(t, job.LoadRun(ctx))
		require.NoError(t, job.Run.LoadRepo(ctx))
		require.EqualValues(t, 2, job.Run.Repo.OwnerID)
		job.WorkflowPayload = []byte(payload)
		pctx, pending := secret_model.WithPendingReferences(ctx)
		secrets, err := getSecretsOfJob(pctx, job)
		require.NoError(t, err)
		for _, v := range secrets {
			assert.NotEqual(t, "hunter2", v)
		}
		require.Equal(t, strings.Contains(payload, "secrets.DB") || strings.Contains(payload, "toJSON(secrets)"), pending.Found(),
			"only a reference the job reads is noted")
		return &actions_model.ActionTask{ID: 77, JobID: job.ID, Job: job}
	}
	resolutions := func(t *testing.T, result string) []*audit_model.Entry {
		var entries []*audit_model.Entry
		require.NoError(t, db.GetEngine(ctx).Where("action = ? AND result = ? AND target_id = ?", "activity.actions_secret.resolved", result, ref.ID).Find(&entries))
		return entries
	}
	withoutTokens := func(secrets map[string]string) map[string]string {
		delete(secrets, "GITHUB_TOKEN")
		delete(secrets, "GITEA_TOKEN")
		delete(secrets, "FORGEJO_TOKEN")
		return secrets
	}

	t.Run("A reference the job doesn't name is not resolved", func(t *testing.T) {
		// (the pick then needs no second pass: taskOf checks it notes nothing)
		secrets, msg := resolveSecretReferences(ctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.SECRET_1 }}\n"))
		assert.Empty(t, msg)
		assert.Equal(t, map[string]string{"SECRET_1": "the sky is blue"}, withoutTokens(secrets))
		assert.Empty(t, fake.Gets())
	})

	const readsDB = "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.DB }} ${{ secrets.SECRET_1 }}\n"
	logOf := func(t *testing.T, task *actions_model.ActionTask) string {
		if task.LogLength == 0 {
			return ""
		}
		rows, err := actions_module.ReadLogs(ctx, false, task.LogFilename, 0, task.LogLength)
		require.NoError(t, err)
		var b strings.Builder
		for _, row := range rows {
			b.WriteString(row.Content + "\n")
		}
		return b.String()
	}

	t.Run("Without a tick the value is empty and the log says so without naming the secret", func(t *testing.T) {
		task := taskOf(t, readsDB)
		task.LogFilename = "not-released.log"
		secrets, msg := resolveSecretReferences(ctx, task)
		assert.Empty(t, msg)
		assert.Equal(t, map[string]string{"SECRET_1": "the sky is blue", "DB": ""}, withoutTokens(secrets))
		assert.Empty(t, fake.Gets(), "the store is not asked")
		log := logOf(t, task)
		assert.Equal(t, NotReleasedNotice(0, 0, 1)+"\n", log)
		assert.Contains(t, log, "not released to this job: 1 (owner: 1).")
		assert.Contains(t, log, `Settings > Actions > Secrets, "Key Vault access"`)
		assert.NotContains(t, log, "audit log", "a repository admin can't read it")
		assert.NotContains(t, log, "DB")
		assert.Empty(t, resolutions(t, audit_model.ResultSuccess))
	})

	refTick := tick(t, ref.ID)

	t.Run("Release rule", func(t *testing.T) {
		var rerunBy int64 // who started the attempt of the job, if it is a rerun
		get := func(t *testing.T, jobID int64, change ...func(*actions_model.ActionRun)) string {
			job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: jobID})
			job.AttemptTriggerUserID = rerunBy
			require.NoError(t, job.LoadRun(ctx))
			require.NoError(t, job.Run.LoadRepo(ctx))
			for _, f := range change {
				f(job.Run)
			}
			job.WorkflowPayload = []byte(readsDB)
			task := &actions_model.ActionTask{ID: 80, JobID: job.ID, Job: job, LogFilename: fmt.Sprintf("release-rule-%d.log", time.Now().UnixNano())}
			gets := len(fake.Gets())
			secrets, msg := resolveSecretReferences(ctx, task)
			require.Empty(t, msg)
			if secrets["DB"] == "" {
				assert.Len(t, fake.Gets(), gets, "the store is not asked")
				if _, has := secrets["DB"]; has { // (a pull_request run from a fork gets no secrets at all, and so no notice)
					assert.Equal(t, NotReleasedNotice(0, 0, 1)+"\n", logOf(t, task))
				}
			}
			return secrets["DB"]
		}
		ref := func(ref string) func(*actions_model.ActionRun) {
			return func(run *actions_model.ActionRun) { run.Ref = ref }
		}
		// the fixture repository has no git data: a ticked job gets the value whatever its workflow file is
		assert.Equal(t, "hunter2", get(t, 600), "a ticked job of a branch")
		assert.Equal(t, "hunter2", get(t, 600, ref("refs/heads/feature/x")))
		assert.Equal(t, "hunter2", get(t, 600, ref("refs/tags/v1")), "a ticked job of a tag")

		// only runs of a branch, a tag or a pull request of the repository itself get one
		for _, r := range []string{"refs/merge-requests/1/head", "refs/changes/01/1/1", "refs/pull/1/head", "refs/headsx/main", "main", ""} {
			assert.Empty(t, get(t, 600, ref(r)), r)
		}
		pull := func(event, ref string, pullID int64, fork bool) func(*actions_model.ActionRun) {
			return func(run *actions_model.ActionRun) {
				run.TriggerEvent, run.Ref, run.PullRequestID, run.IsForkPullRequest = event, ref, pullID, fork
			}
		}
		assert.Equal(t, "hunter2", get(t, 600, pull("pull_request", "refs/pull/1/head", 5, false)), "a pull request of the repository itself")
		assert.Equal(t, "hunter2", get(t, 600, pull("pull_request_target", "refs/pull/1/head", 5, false)))
		assert.Empty(t, get(t, 600, pull("pull_request_target", "refs/pull/1/head", 5, true)), "a pull request from a fork (or by AGit)")
		assert.Empty(t, get(t, 600, pull("push", "refs/pull/1/head", 5, false)), "a pull request ref on another event")
		assert.Empty(t, get(t, 600, pull("pull_request", "refs/pull/1/head", 0, false)), "a run without its pull request")
		for _, r := range []string{"refs/pull/1/merge", "refs/pull/x/head", "refs/pull/1/head/x", "refs/pull//head", "refs/pull-requests/1/from"} {
			assert.Empty(t, get(t, 600, pull("pull_request", r, 5, false)), r)
		}
		// a pull request event of the repository itself whose ref is a commit: a merged one that is closed, a review
		const sha = "0123456789abcdef0123456789abcdef01234567"
		assert.Equal(t, "hunter2", get(t, 600, pull("pull_request", sha, 5, false)), "a merged pull request")
		assert.Equal(t, "hunter2", get(t, 600, pull("pull_request_target", sha+sha[:24], 5, false)), "a SHA-256 commit")
		for _, event := range []string{"pull_request_review", "pull_request_review_comment"} {
			assert.Equal(t, "hunter2", get(t, 600, pull(event, sha, 5, false)), event)
			assert.Equal(t, "hunter2", get(t, 600, pull(event, "refs/pull/1/head", 5, false)), event)
			assert.Empty(t, get(t, 600, pull(event, sha, 5, true)), "a review of a pull request from a fork")
			assert.Empty(t, get(t, 600, pull(event, sha, 0, false)), "a run without its pull request")
		}
		assert.Empty(t, get(t, 600, pull("push", sha, 5, false)), "a commit as the ref of another event")
		assert.Empty(t, get(t, 600, pull("pull_request", sha[:39], 5, false)), "no full commit ID")
		assert.Empty(t, get(t, 600, pull("pull_request", sha[:39]+"g", 5, false)))

		// whoever started the run must be able to write the code of the repository now
		by := func(userID int64, event, ref string) func(*actions_model.ActionRun) {
			return func(run *actions_model.ActionRun) { run.TriggerUserID, run.TriggerEvent, run.Ref = userID, event, ref }
		}
		assert.Equal(t, "hunter2", get(t, 600, by(1, "push", "refs/heads/main")), "a site admin")
		assert.Empty(t, get(t, 600, by(4, "release", "refs/tags/v1")), "a tag by a user who can't write the code")
		assert.Empty(t, get(t, 600, by(4, "issue_comment", "refs/heads/main")), "a comment by a reader")
		assert.Empty(t, get(t, 600, by(user_model.GhostUserID, "push", "refs/heads/main")))
		assert.Empty(t, get(t, 600, by(0, "push", "refs/heads/main")))
		assert.Empty(t, get(t, 600, by(99999, "push", "refs/heads/main")), "a user who is gone")
		require.NoError(t, db.Insert(ctx, &repo_model.Collaboration{RepoID: 63, UserID: 4, Mode: perm_model.AccessModeRead}))
		assert.Empty(t, get(t, 600, by(4, "push", "refs/heads/main")), "a collaborator who reads")
		_, err := db.GetEngine(ctx).Exec("UPDATE collaboration SET mode = ? WHERE repo_id = 63 AND user_id = 4", perm_model.AccessModeWrite)
		require.NoError(t, err)
		require.NoError(t, access_model.RecalculateUserAccess(ctx, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 63}), 4))
		assert.Equal(t, "hunter2", get(t, 600, by(4, "push", "refs/heads/main")), "a collaborator who writes")
		// and so must whoever ran the job again
		rerunBy = 4
		assert.Equal(t, "hunter2", get(t, 600))
		rerunBy = 5
		assert.Empty(t, get(t, 600, by(2, "push", "refs/heads/main")), "run again by a user who can't write the code")
		rerunBy = user_model.ActionsUserID
		assert.Empty(t, get(t, 600, by(2, "push", "refs/heads/main")), "run again with a job token")
		rerunBy = 0
		// a user who can no longer sign in starts nothing that gets it, whatever rights the account still has
		disable := func(t *testing.T, userID int64, col string, value bool) {
			t.Helper()
			_, err := db.GetEngine(ctx).Exec("UPDATE `user` SET "+col+" = ? WHERE id = ?", value, userID)
			require.NoError(t, err)
		}
		for userID, name := range map[int64]string{4: "a writer", 1: "a site admin", 2: "the owner"} {
			disable(t, userID, "is_active", false)
			assert.Empty(t, get(t, 600, by(userID, "push", "refs/heads/main")), name+" who is deactivated")
			disable(t, userID, "is_active", true)
			disable(t, userID, "prohibit_login", true)
			assert.Empty(t, get(t, 600, by(userID, "push", "refs/heads/main")), name+" who may not sign in")
			disable(t, userID, "prohibit_login", false)
			assert.Equal(t, "hunter2", get(t, 600, by(userID, "push", "refs/heads/main")), name)
		}
		// both users are checked: a writer's rerun of a run that a deactivated user started
		disable(t, 2, "is_active", false)
		rerunBy = 4
		assert.Empty(t, get(t, 600, by(2, "push", "refs/heads/main")), "run again by a writer, started by a deactivated user")
		disable(t, 2, "is_active", true)
		assert.Equal(t, "hunter2", get(t, 600, by(2, "push", "refs/heads/main")))
		rerunBy = 0
		// an organization starts the runs of its deploy keys' pushes: it has no sign-in to lose
		orgRepo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
		org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: orgRepo.OwnerID})
		require.True(t, org.IsOrganization())
		disable(t, org.ID, "is_active", false)
		ok, err := canWriteCode(ctx, orgRepo, org.ID)
		require.NoError(t, err)
		assert.True(t, ok, "the organization that owns the repository")
		disable(t, org.ID, "is_active", true)
		ok, err = canWriteCode(ctx, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 63}), org.ID)
		require.NoError(t, err)
		assert.False(t, ok, "an organization that doesn't own it")
		// never a run a job token started
		assert.Empty(t, get(t, 600, by(user_model.ActionsUserID, "workflow_dispatch", "refs/heads/main")), "started with a job token")
		// a schedule's run is started by whoever pushed the default branch last: the same rule applies to them
		schedule := func(pusher int64) func(run *actions_model.ActionRun) {
			return func(run *actions_model.ActionRun) {
				run.TriggerUserID, run.TriggerEvent, run.ScheduleID = pusher, "schedule", 7
			}
		}
		assert.Equal(t, "hunter2", get(t, 600, schedule(2)), "a schedule of a writer's push")
		assert.Empty(t, get(t, 600, schedule(user_model.ActionsUserID)), "a schedule of a push with a job token, or made without a push")
		assert.Empty(t, get(t, 600, schedule(5)), "a schedule of a push by a user who can't write the code now")
		disable(t, 2, "is_active", false)
		assert.Empty(t, get(t, 600, schedule(2)), "a schedule of a push by a deactivated user")
		disable(t, 2, "is_active", true)
		rerunBy = user_model.ActionsUserID
		assert.Empty(t, get(t, 600, schedule(2)), "a schedule run again with a job token")
		rerunBy = 5
		assert.Empty(t, get(t, 600, schedule(2)), "a schedule run again by a user who can't write the code")
		rerunBy = 4
		assert.Equal(t, "hunter2", get(t, 600, schedule(2)), "a schedule run again by a writer")
		assert.Empty(t, get(t, 600, schedule(user_model.ActionsUserID)), "a schedule of a push with a job token, run again by a writer")
		rerunBy = 0

		// and never a run in a mirror
		assert.Empty(t, get(t, 600, func(run *actions_model.ActionRun) { run.Repo.IsMirror = true }), "a push run in a pull mirror")

		// jobs 602 and 604 are runs of a pull request from a fork (pull_request_target and pull_request)
		assert.Empty(t, get(t, 602), "a pull request from a fork, even of a ticked job")
		assert.Empty(t, get(t, 604))

		// a tick for another job of the same file doesn't count
		_, err = db.GetEngine(ctx).ID(refTick.ID).Cols("job_id").Update(&secret_model.ReferenceTick{JobID: "other"})
		require.NoError(t, err)
		assert.Empty(t, get(t, 600), "another job's tick")
		_, err = db.GetEngine(ctx).Exec("UPDATE secret_reference_tick SET job_id = '' WHERE id = ?", refTick.ID)
		require.NoError(t, err)
		assert.Equal(t, "hunter2", get(t, 600))
	})

	t.Run("Downloads follow the release rule", func(t *testing.T) {
		cert, err := secret_model.InsertSecretReference(ctx, 2, 0, 0, 0, "CERT", &secret_model.Reference{
			Provider: secret_model.ProviderAzureKeyVault, ConnectionID: c.ID, Vault: vault, Name: "db-cert", Type: secret_model.TypeFile,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, secret_model.DeleteSecret(ctx, cert)) }()
		fake.Set("db-cert", "", "PEM")
		tick(t, cert.ID)
		task := taskOf(t, readsDB)
		_, content, err := referenceFileForTask(ctx, task, "cert")
		require.NoError(t, err)
		assert.Equal(t, "PEM", string(content))

		gets := len(fake.Gets())
		task.Job.Run.Ref = "refs/merge-requests/1/head"
		_, _, err = referenceFileForTask(ctx, task, "cert")
		require.ErrorIs(t, err, ErrReferenceNotReleased)
		task.Job.Run.Ref = "refs/tags/v1"
		task.Job.Run.Repo.IsMirror = true
		_, _, err = referenceFileForTask(ctx, task, "cert")
		require.ErrorIs(t, err, ErrReferenceNotReleased)
		assert.Len(t, fake.Gets(), gets)
		task.Job.Run.Repo.IsMirror = false

		// a lookup that panics doesn't keep the task's next download waiting
		conn := unittest.AssertExistsAndLoadBean(t, &secret_model.AzureConnection{ID: c.ID})
		setClientSecret := func(v string) {
			_, err := db.GetEngine(ctx).ID(c.ID).Cols("client_secret").Update(&secret_model.AzureConnection{ClientSecret: v})
			require.NoError(t, err)
		}
		setClientSecret("") // it signs in with an assertion
		defer setClientSecret(conn.ClientSecret)
		func() {
			defer test.MockVariableValue(&externalsecret.SignAssertion, func(map[string]any) (string, error) { panic("no key") })()
			assert.Panics(t, func() { _, _, _ = referenceFileForTask(ctx, task, "cert") })
		}()
		setClientSecret(conn.ClientSecret)
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, content, err = referenceFileForTask(wctx, task, "cert")
		require.NoError(t, err)
		assert.Equal(t, "PEM", string(content))
	})

	t.Run("Only a download that did not reach the store is not counted", func(t *testing.T) {
		cert, err := secret_model.InsertSecretReference(ctx, 2, 0, 0, 0, "SLOW_CERT", &secret_model.Reference{
			Provider: secret_model.ProviderAzureKeyVault, ConnectionID: c.ID, Vault: vault, Name: "db-slow-cert", Type: secret_model.TypeFile,
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, secret_model.DeleteSecret(ctx, cert)) }()
		fake.Set("db-slow-cert", "", "PEM")
		tick(t, cert.ID)
		task := taskOf(t, readsDB)
		task.ID = 9100

		// the owner's one slot is taken by another job for a while: the downloads wait for it in vain
		func() {
			defer test.MockVariableValue(&externalsecret.MaxConcurrentPerOwner, 1)()
			fake.SetDelay(time.Second)
			defer fake.SetDelay(0)
			held := make(chan error, 1)
			go func() {
				_, err := externalsecret.NewSession().Resolve(ctx, ref)
				held <- err
			}()
			time.Sleep(200 * time.Millisecond)
			gets := len(fake.Gets())
			func() {
				defer test.MockVariableValue(&externalsecret.RequestTimeout, 20*time.Millisecond)()
				for range MaxReferenceDownloadsPerTask + 1 {
					_, _, err := referenceFileForTask(ctx, task, "slow_cert")
					require.Equal(t, externalsecret.ReasonBusy, externalsecret.Reason(err), "%v", err)
				}
			}()
			require.NoError(t, <-held)
			assert.Len(t, fake.Gets(), gets+1, "only the other job reached the store")
		}()

		// a store that was asked and was too slow, or refused, is counted
		func() {
			defer test.MockVariableValue(&externalsecret.RequestTimeout, 20*time.Millisecond)()
			fake.SetDelay(200 * time.Millisecond)
			defer fake.SetDelay(0)
			for range MaxReferenceDownloadsPerTask - 1 {
				_, _, err := referenceFileForTask(ctx, task, "slow_cert")
				require.Equal(t, externalsecret.ReasonTimeout, externalsecret.Reason(err), "%v", err)
			}
			// the fake notes a read once its delay is over, after the download gave up: wait for them, or they
			// land in a later test's count
			require.Eventually(t, func() bool { return fake.ConcurrentGets() == 0 }, 5*time.Second, 10*time.Millisecond)
		}()
		fake.SetStatus(http.StatusForbidden)
		defer fake.SetStatus(0)
		_, _, err = referenceFileForTask(ctx, task, "slow_cert")
		require.True(t, externalsecret.IsError(err), "%v", err)
		require.False(t, externalsecret.Retryable(err))
		_, _, err = referenceFileForTask(ctx, task, "slow_cert")
		require.ErrorIs(t, err, ErrTooManyReferenceDownloads)
	})

	t.Run("Resolved", func(t *testing.T) {
		secrets, msg := resolveSecretReferences(ctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.DB }} ${{ secrets.SECRET_1 }}\n"))
		assert.Empty(t, msg)
		assert.Equal(t, map[string]string{"SECRET_1": "the sky is blue", "DB": "hunter2"}, withoutTokens(secrets))
		entries := resolutions(t, audit_model.ResultSuccess)
		require.NotEmpty(t, entries)
		entries = entries[len(entries)-1:]
		assert.Contains(t, entries[0].Data, `"version":"0123456789abcdef0123456789abcdef"`)
		assert.Contains(t, entries[0].Data, `"task_id":77`)
		assert.NotContains(t, entries[0].Data, "hunter2")
	})

	t.Run("Dynamic access resolves every ticked reference", func(t *testing.T) {
		secrets, _ := resolveSecretReferences(ctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ toJSON(secrets) }}\n"))
		assert.Equal(t, "hunter2", secrets["DB"])
		assert.Empty(t, secrets["DB_JSON"], "not ticked")
		jsonRef := unittest.AssertExistsAndLoadBean(t, &secret_model.Secret{OwnerID: 2, Name: "DB_JSON"})
		tick(t, jsonRef.ID)
		secrets, msg := resolveSecretReferences(ctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ toJSON(secrets) }}\n"))
		assert.Empty(t, msg)
		assert.Equal(t, "hunter2", secrets["DB"])
		assert.JSONEq(t, `{"user":"alice"}`, secrets["DB_JSON"])
	})

	// job 610 is the inner job of a workflow call whose caller, job 611, maps the secrets: the mapping sees the values
	t.Run("A reusable workflow's mapping transforms the values", func(t *testing.T) {
		_, err := db.GetEngine(ctx).Exec("UPDATE action_run_job SET workflow_payload = ? WHERE id = 611", `"on":
  workflow_dispatch:
jobs:
  invoke-reusable:
    uses: ./.forgejo/workflows/produce-specific.yml
    secrets:
      upper: ${{ format('{0}!', secrets.db) }}
      user: ${{ fromJSON(secrets.db_json).user }}
      same: ${{ secrets.db == 'hunter2' }}
      plain: ${{ secrets.secret_1 }}
__metadata:
  workflow_call_id: b5a9f46f1f2513d7777fde50b169d323a6519e349cc175484c947ac315a209ed
`)
		require.NoError(t, err)
		job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: 610})
		pctx, pending := secret_model.WithPendingReferences(ctx)
		_, err = getSecretsOfJob(pctx, job)
		require.NoError(t, err)
		require.True(t, pending.Found(), "the caller's references are noted")

		secrets, msg := resolveSecretReferences(ctx, &actions_model.ActionTask{ID: 78, JobID: job.ID, Job: job})
		assert.Empty(t, msg)
		assert.Equal(t, map[string]string{"UPPER": "hunter2!", "USER": "alice", "SAME": "true", "PLAIN": "the sky is blue"}, withoutTokens(secrets))
	})

	// with secrets: inherit, the inner job's names decide: a reference it doesn't read is not resolved, even a failing one
	t.Run("An inherited reference the reusable workflow doesn't name is not resolved", func(t *testing.T) {
		broken, err := secret_model.InsertSecretReference(ctx, 2, 0, 0, 0, "BROKEN", &secret_model.Reference{
			Provider: secret_model.ProviderAzureKeyVault, ConnectionID: c.ID, Vault: vault, Name: "db-missing",
		})
		require.NoError(t, err)
		defer func() { require.NoError(t, secret_model.DeleteSecret(ctx, broken)) }()
		_, err = db.GetEngine(ctx).Exec("UPDATE action_run_job SET workflow_payload = ? WHERE id = 611", `"on":
  workflow_dispatch:
jobs:
  invoke-reusable:
    uses: ./.forgejo/workflows/produce-specific.yml
    secrets: inherit
__metadata:
  workflow_call_id: b5a9f46f1f2513d7777fde50b169d323a6519e349cc175484c947ac315a209ed
`)
		require.NoError(t, err)
		job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: 610})
		job.WorkflowPayload = []byte(strings.Replace(string(job.WorkflowPayload), `echo "OK!"`, "echo ${{ secrets.DB }}", 1))
		require.NoError(t, job.LoadRun(ctx))
		require.NoError(t, job.Run.LoadRepo(ctx))
		secrets, msg := resolveSecretReferences(ctx, &actions_model.ActionTask{ID: 79, JobID: job.ID, Job: job})
		assert.Empty(t, msg)
		assert.Equal(t, "hunter2", secrets["DB"])
		assert.NotContains(t, secrets, "BROKEN")
		assert.NotContains(t, secrets, "DB_JSON")
		for _, get := range fake.Gets() {
			assert.NotContains(t, get, "db-missing")
		}
	})

	// the inner job's environment secret overrides the organization's reference its caller passes on with
	// secrets: inherit: the reference is not asked for (no read, no notice, no failure)
	t.Run("An inherited reference the inner job's environment overrides is not asked for", func(t *testing.T) {
		actx := audit_model.WithSystem(ctx, "test")
		prod := newEnvironment(t, &actions_model.ActionEnvironment{Name: "prod"})
		defer func() {
			require.NoError(t, actions_model.DeleteEnvironment(actx, prod, func(context.Context) error { return nil }))
		}()
		_, err := secret_model.InsertEncryptedEnvironmentSecret(actx, 0, 63, prod.ID, "DB", "env-db")
		require.NoError(t, err)
		_, err = db.GetEngine(ctx).Exec("UPDATE action_run_job SET repo_id = 63, attempt = 1, environment_name = 'prod' WHERE id = 610")
		require.NoError(t, err)
		_, err = db.GetEngine(ctx).Exec("UPDATE action_run_job SET workflow_payload = ? WHERE id = 611", `"on":
  workflow_dispatch:
jobs:
  invoke-reusable:
    uses: ./.forgejo/workflows/produce-specific.yml
    secrets: inherit
__metadata:
  workflow_call_id: b5a9f46f1f2513d7777fde50b169d323a6519e349cc175484c947ac315a209ed
`)
		require.NoError(t, err)
		job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: 610})
		job.WorkflowPayload = []byte(strings.Replace(string(job.WorkflowPayload), `echo "OK!"`, "echo ${{ secrets.DB }}", 1))
		require.NoError(t, db.Insert(ctx, &actions_model.ActionDeployment{RepoID: 63, EnvironmentID: prod.ID, RunID: job.RunID, JobID: job.ID, Attempt: job.Attempt, Status: actions_model.DeploymentReleased}))
		defer func() {
			_, err := db.GetEngine(ctx).Exec("DELETE FROM action_deployment WHERE job_id = 610")
			require.NoError(t, err)
			_, err = db.GetEngine(ctx).Exec("UPDATE action_run_job SET environment_name = '' WHERE id = 610")
			require.NoError(t, err)
		}()

		pctx, pending := secret_model.WithPendingReferences(ctx)
		got, err := getSecretsOfJob(pctx, job)
		require.NoError(t, err)
		assert.Equal(t, "env-db", got["DB"])
		assert.False(t, pending.Found(), "the pick needs no second pass")

		// ticked or not, and even with a store that fails
		for _, ticked := range []bool{true, false} {
			if !ticked {
				require.NoError(t, secret_model.DeleteTicksOfSecret(ctx, ref.ID))
				defer tick(t, ref.ID)
			}
			gets, resolved := len(fake.Gets()), len(resolutions(t, audit_model.ResultSuccess))
			require.NoError(t, job.LoadRun(ctx))
			require.NoError(t, job.Run.LoadRepo(ctx))
			task := &actions_model.ActionTask{ID: 81, JobID: job.ID, Job: job, Attempt: job.Attempt, LogFilename: "inner-environment.log"}
			secrets, msg := resolveSecretReferences(ctx, task)
			assert.Empty(t, msg)
			assert.Equal(t, "env-db", secrets["DB"])
			assert.Len(t, fake.Gets(), gets, "no vault read")
			assert.Len(t, resolutions(t, audit_model.ResultSuccess), resolved)
			assert.Zero(t, task.LogLength, "no notice")
		}
	})

	t.Run("The references of a fetch request share a time budget", func(t *testing.T) {
		defer test.MockVariableValue(&ResolveBudget, 0)()
		_, msg := resolveSecretReferences(ctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.DB }}\n"))
		assert.Equal(t, "Key vault secret 1 of this job, a secret of the repository's owner, could not be read: the store did not answer in time. The job's ticked cells in the repository's Settings > Actions > Secrets, \"Key Vault access\", show the secrets it reads.", msg)

		// a request's deadline is set once: a later task of the same request gets what is left of it, not a new one
		rctx := WithResolveDeadline(ctx)
		ResolveBudget = time.Hour
		assert.True(t, ResolveDeadlinePassed(WithResolveDeadline(rctx)))
		_, msg = resolveSecretReferences(rctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.DB }}\n"))
		assert.Equal(t, "Key vault secret 1 of this job, a secret of the repository's owner, could not be read: the store did not answer in time. The job's ticked cells in the repository's Settings > Actions > Secrets, \"Key Vault access\", show the secrets it reads.", msg)
		assert.False(t, ResolveDeadlinePassed(WithResolveDeadline(ctx)))
	})

	t.Run("Revoked grant fails the job", func(t *testing.T) {
		require.NoError(t, secret_model.DeleteGrant(ctx, g.ID))
		secrets, msg := resolveSecretReferences(ctx, taskOf(t, "jobs:\n  j:\n    steps:\n      - run: echo ${{ secrets.DB }}\n"))
		assert.Nil(t, secrets)
		assert.Equal(t, "Key vault secret 1 of this job, a secret of the repository's owner, could not be read: no grant allows this reference here (it may have been revoked). The job's ticked cells in the repository's Settings > Actions > Secrets, \"Key Vault access\", show the secrets it reads.", msg)
		assert.NotContains(t, msg, "DB", "the log of a private repository names no secret either: it can be made public")
		entries := resolutions(t, audit_model.ResultFailure)
		require.NotEmpty(t, entries)
		assert.Contains(t, entries[len(entries)-1].Data, `"reason":"no_grant"`)
	})
}

// A task whose reference failed is stopped even when the runner gave up on the request (its context is cancelled).
func TestFailTaskForSecretAfterCancel(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	task := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47})
	require.Equal(t, actions_model.StatusRunning, task.Status)
	task.LogFilename, task.LogSize, task.LogLength, task.LogIndexes = "fail-after-cancel.log", 0, 0, nil // the fixture's log file doesn't exist
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, failTaskForSecret(ctx, task, "Key vault secret 1 of this job, a secret of the repository's owner, could not be read: the store did not answer in time. The job's ticked cells in the repository's Settings > Actions > Secrets, \"Key Vault access\", show the secrets it reads."))
	task = unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47})
	assert.Equal(t, actions_model.StatusFailure, task.Status)
	assert.EqualValues(t, 1, task.LogLength)
}

// Only a person ticks: the Actions user and the identity of an organization, project or repository access token
// never do, whatever the reference.
func TestMayTickReference(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3}) // of org3; user2 is an owner, user4 is not
	own, org := &secret_model.Secret{ID: 1, RepoID: repo.ID}, &secret_model.Secret{ID: 2, OwnerID: repo.OwnerID}
	for _, tc := range []struct {
		name     string
		doer     *user_model.User
		own, org bool
	}{
		{"organization owner", unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2}), true, true},
		{"site admin", unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1}), true, true},
		{"repository admin", unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4}), true, false},
		{"Actions user", user_model.NewActionsUser(), false, false},
		{"access token identity", user_model.NewAccessTokenBot(&auth_model.AccessToken{ID: 7, OwnerType: auth_model.AccessTokenOwnerRepo, OwnerID: repo.ID}), false, false},
		{"nobody", nil, false, false},
	} {
		ok, err := MayTickReference(ctx, tc.doer, repo, own)
		require.NoError(t, err)
		assert.Equal(t, tc.own, ok, tc.name)
		ok, err = MayTickReference(ctx, tc.doer, repo, org)
		require.NoError(t, err)
		assert.Equal(t, tc.org, ok, tc.name)
	}
	// a reference of another owner is nobody's to tick here
	ok, err := MayTickReference(ctx, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1}), repo, &secret_model.Secret{ID: 3, OwnerID: 999})
	require.NoError(t, err)
	assert.False(t, ok)
}

// A task reads one key vault file at a time, and each reference a few times at most.
func TestReferenceDownloadLimit(t *testing.T) {
	ctx := t.Context()
	for range MaxReferenceDownloadsPerTask {
		done, err := referenceDownload(ctx, 9001, 10)
		require.NoError(t, err)
		done(false)
	}
	_, err := referenceDownload(ctx, 9001, 10)
	require.ErrorIs(t, err, ErrTooManyReferenceDownloads)

	// another reference of the task, and another task, have their own count
	done, err := referenceDownload(ctx, 9001, 11)
	require.NoError(t, err)

	// while that lookup runs, the task's next one waits, another task's doesn't
	other, err := referenceDownload(ctx, 9002, 10)
	require.NoError(t, err)
	other(false)
	// a wait that is given up is no download: it doesn't count
	for range MaxReferenceDownloadsPerTask + 1 {
		wctx, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		_, err = referenceDownload(wctx, 9001, 12)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}
	done(false)

	// neither does a lookup that failed in a way that can pass when it is tried again
	for range MaxReferenceDownloadsPerTask + 1 {
		done, err = referenceDownload(ctx, 9001, 12)
		require.NoError(t, err)
		done(true)
	}
	for range MaxReferenceDownloadsPerTask {
		done, err = referenceDownload(ctx, 9001, 12)
		require.NoError(t, err)
		done(false)
	}
	_, err = referenceDownload(ctx, 9001, 12)
	require.ErrorIs(t, err, ErrTooManyReferenceDownloads)
}
