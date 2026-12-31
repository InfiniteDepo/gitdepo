// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	unit_model "forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	api "forgejo.org/modules/structs"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/services/externalsecret"
	"forgejo.org/services/externalsecret/externalsecrettest"
	pull_service "forgejo.org/services/pull"
	repo_service "forgejo.org/services/repository"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests/forgery"

	runnerv1 "code.forgejo.org/forgejo/actions-proto/runner/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const tickVault = "https://kv1.vault.azure.net"

// tickWorkflow is the workflow file of the tick tests: one job that reads the reference DB.
const (
	tickWorkflowPath = ".forgejo/workflows/uses-db.yml"
	tickWorkflow     = `on:
  push:
  pull_request:
  workflow_dispatch:
  schedule:
    - cron: '0 0 1 1 *'
jobs:
  job1:
    runs-on: ubuntu-latest
    steps:
      - run: echo ${{ secrets.DB }}
`
)

// tickVaultGrant makes a connection with a grant for everything to owner (for its own references) and one to each of
// repos (for theirs).
func tickVaultGrant(t *testing.T, name string, ownerID int64, repos ...*repo_model.Repository) *secret_model.AzureConnection {
	t.Helper()
	ctx := audit_model.WithSystem(t.Context(), "test")
	c := &secret_model.AzureConnection{Name: name, Cloud: "public", TenantID: "tenant-1", ClientID: "client-1", Vaults: []string{tickVault}}
	require.NoError(t, externalsecret.SaveConnection(ctx, c, "s3cret-of-the-principal", false))
	require.NoError(t, secret_model.InsertGrant(ctx, &secret_model.ReferenceGrant{ConnectionID: c.ID, Vault: tickVault, SecretPattern: "*", OwnerID: ownerID}))
	for _, repo := range repos {
		require.NoError(t, secret_model.InsertGrant(ctx, &secret_model.ReferenceGrant{ConnectionID: c.ID, Vault: tickVault, SecretPattern: "*", OwnerID: repo.OwnerID, GroupID: repo.GroupID, RepoID: repo.ID}))
	}
	return c
}

func tickReference(t *testing.T, c *secret_model.AzureConnection, ownerID, repoID int64, name, vaultName, refType string) *secret_model.Secret {
	t.Helper()
	s, err := secret_model.InsertSecretReference(audit_model.WithSystem(t.Context(), "test"), ownerID, 0, repoID, 0, name, &secret_model.Reference{
		Provider: secret_model.ProviderAzureKeyVault, ConnectionID: c.ID, Vault: tickVault, Name: vaultName, Type: refType,
	})
	require.NoError(t, err)
	return s
}

// webTick ticks (or unticks) a cell of the repository's Key Vault access table.
func webTick(t *testing.T, session *TestSession, repo *repo_model.Repository, secretID int64, on bool, status int) {
	t.Helper()
	session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/settings/actions/secrets/tick", map[string]string{
		"workflow": tickWorkflowPath, "job": "job1", "secret_id": fmt.Sprint(secretID), "on": fmt.Sprint(on),
	}), status)
}

func taskLog(t *testing.T, taskID int64) string {
	t.Helper()
	task := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: taskID})
	if task.LogLength == 0 {
		return ""
	}
	r, err := actions_module.OpenLogs(t.Context(), task.LogInStorage, task.LogFilename)
	require.NoError(t, err)
	defer r.Close()
	text, err := io.ReadAll(r)
	require.NoError(t, err)
	return string(text)
}

// The release rule, once per way a run starts: a job that is ticked gets the reference on every branch and tag of its
// repository and in its own pull requests, whatever its workflow file holds there; a job that is not ticked, and a
// pull request from a fork, never.
func TestActionsSecretReferenceRelease(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		fake := externalsecrettest.New(t)
		fake.Set("db-password", "", "hunter2-from-vault")
		ctx := t.Context()

		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		repo := createFetchTaskTestRepository(t, user2, "uses-db.yml", tickWorkflow)
		ref := tickReference(t, tickVaultGrant(t, "release", user2.ID, repo), 0, repo.ID, "DB", "db-password", "")
		session := loginUser(t, user2.Name)
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
		runner := newMockRunner()
		runner.registerAsRepoRunner(t, user2.Name, repo.Name, "mock-runner", []string{"ubuntu-latest"})

		// commit writes path on branch (made from `from` if it is new) and returns the commit
		commit := func(t *testing.T, from, branch, path, content string) string {
			t.Helper()
			op, last := "create", ""
			if path == tickWorkflowPath {
				op = "update"
				var err error
				last, err = gitrepo.GetBranchCommitID(git.DefaultContext, repo, from)
				require.NoError(t, err)
			}
			resp, err := files_service.ChangeRepoFiles(git.DefaultContext, repo, user2, &files_service.ChangeRepoFilesOptions{
				Files:     []*files_service.ChangeRepoFile{{Operation: op, TreePath: path, ContentReader: strings.NewReader(content)}},
				OldBranch: from, NewBranch: branch, Message: "change " + path, LastCommitID: last,
			})
			require.NoError(t, err)
			return resp.Commit.SHA
		}
		// next is the one waiting job: it must be of a run of event on ref; it returns what the job got for DB
		next := func(t *testing.T, event, ref string) (string, *runnerv1.Task) {
			t.Helper()
			task := runner.fetchTask(t)
			stored := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: task.Id})
			job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: stored.JobID})
			run := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: job.RunID})
			require.Equal(t, event, run.TriggerEvent)
			require.Equal(t, ref, run.Ref)
			value, has := task.Secrets["DB"]
			if run.IsForkPullRequest {
				require.False(t, has)
			}
			return value, task
		}
		const released = "hunter2-from-vault"
		refused := func(t *testing.T, event, ref string) {
			t.Helper()
			value, task := next(t, event, ref)
			assert.Empty(t, value)
			log := taskLog(t, task.Id)
			assert.Contains(t, log, actions_service.NotReleasedNotice(1, 0, 0))
			assert.NotContains(t, log, "DB", "the log doesn't name the secret")
		}
		dispatch := func(t *testing.T, branch string) {
			t.Helper()
			MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/%s/actions/workflows/uses-db.yml/dispatches", repo.FullName()),
				&api.DispatchWorkflowOption{Ref: branch}).AddTokenAuth(token), http.StatusNoContent)
		}
		schedule := func(t *testing.T) {
			t.Helper()
			schedules, err := db.Find[actions_model.ActionSchedule](ctx, actions_model.FindScheduleOptions{RepoID: repo.ID})
			require.NoError(t, err)
			require.Len(t, schedules, 1)
			require.NoError(t, actions_service.CreateScheduleTask(ctx, schedules[0]))
		}
		tag := func(t *testing.T, name, target string) {
			t.Helper()
			createNewTagUsingAPI(t, token, user2.Name, repo.Name, name, target, "")
		}
		t.Run("no tick: nothing is released", func(t *testing.T) {
			refused(t, "push", "refs/heads/main")
			assert.Empty(t, fake.Gets(), "the vault is not asked")
		})

		webTick(t, session, repo, ref.ID, true, http.StatusSeeOther)
		assert.Equal(t, user2.ID, unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceTick{RepoID: repo.ID, SecretID: ref.ID}).TickedBy)

		t.Run("a ticked job, however the run starts", func(t *testing.T) {
			commit(t, "main", "feature", "notes.txt", "notes")
			value, task := next(t, "push", "refs/heads/feature")
			assert.Equal(t, released, value, "push")
			assert.NotContains(t, taskLog(t, task.Id), "not released")

			dispatch(t, "main")
			value, _ = next(t, "workflow_dispatch", "refs/heads/main")
			assert.Equal(t, released, value, "workflow_dispatch")

			// the schedule was made when Actions was turned on, not by a push: it gets nothing until a person pushes
			schedule(t)
			refused(t, "schedule", "refs/heads/main")
			commit(t, "main", "main", "pushed.txt", "pushed")
			value, _ = next(t, "push", "refs/heads/main")
			assert.Equal(t, released, value, "push to the default branch")
			schedule(t)
			value, _ = next(t, "schedule", "refs/heads/main")
			assert.Equal(t, released, value, "schedule")

			tag(t, "v1", "main")
			value, _ = next(t, "push", "refs/tags/v1")
			assert.Equal(t, released, value, "a tag")
		})

		// whoever can write to the repository is trusted with a ticked job: its workflow file may change on any branch
		t.Run("a ticked job whose workflow file was edited on a branch", func(t *testing.T) {
			commit(t, "feature", "feature", tickWorkflowPath, tickWorkflow+"      - run: echo more\n")
			value, _ := next(t, "push", "refs/heads/feature")
			assert.Equal(t, released, value, "push")
			dispatch(t, "feature")
			value, _ = next(t, "workflow_dispatch", "refs/heads/feature")
			assert.Equal(t, released, value, "workflow_dispatch")
			tag(t, "v2", "feature")
			value, _ = next(t, "push", "refs/tags/v2")
			assert.Equal(t, released, value, "a tag")
		})

		// a pull request of the repository itself is written by people who can write to it, as a branch is
		t.Run("a pull request of the repository itself", func(t *testing.T) {
			pr := &issues_model.PullRequest{
				HeadRepoID: repo.ID, BaseRepoID: repo.ID, HeadBranch: "feature", BaseBranch: "main", HeadRepo: repo, BaseRepo: repo, Type: issues_model.PullRequestGitea,
			}
			require.NoError(t, pull_service.NewPullRequest(git.DefaultContext, repo,
				&issues_model.Issue{RepoID: repo.ID, Title: "from a branch", PosterID: user2.ID, Poster: user2, IsPull: true}, nil, nil, pr, nil))
			value, _ := next(t, "pull_request", fmt.Sprintf("refs/pull/%d/head", pr.Index))
			assert.Equal(t, released, value)
		})

		t.Run("a pull request from a fork, even of a ticked job", func(t *testing.T) {
			user4 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
			fork, err := repo_service.ForkRepositoryAndUpdates(git.DefaultContext, user2, user4, repo_service.ForkRepoOptions{BaseRepo: repo, Name: "tick-fork"})
			require.NoError(t, err)
			_, err = files_service.ChangeRepoFiles(git.DefaultContext, fork, user4, &files_service.ChangeRepoFilesOptions{
				Files:     []*files_service.ChangeRepoFile{{Operation: "create", TreePath: "fork.txt", ContentReader: strings.NewReader("fork")}},
				OldBranch: "main", NewBranch: "fork-branch", Message: "from the fork",
			})
			require.NoError(t, err)
			pr := &issues_model.PullRequest{
				HeadRepoID: fork.ID, BaseRepoID: repo.ID, HeadBranch: "fork-branch", BaseBranch: "main", HeadRepo: fork, BaseRepo: repo, Type: issues_model.PullRequestGitea,
			}
			require.NoError(t, pull_service.NewPullRequest(git.DefaultContext, repo,
				&issues_model.Issue{RepoID: repo.ID, Title: "from a fork", PosterID: user4.ID, Poster: user4, IsPull: true}, nil, nil, pr, nil))
			var run actions_model.ActionRun
			require.Eventually(t, func() bool {
				has, err := db.GetEngine(db.DefaultContext).Where("repo_id = ? AND is_fork_pull_request = ?", repo.ID, true).Get(&run)
				return err == nil && has
			}, 30*1e9, 1e8)
			// a maintainer approves the run
			_, err = db.GetEngine(ctx).ID(run.ID).Cols("need_approval").Update(&actions_model.ActionRun{})
			require.NoError(t, err)
			_, err = db.GetEngine(ctx).Where("run_id = ?", run.ID).Cols("status").Update(&actions_model.ActionRunJob{Status: actions_model.StatusWaiting})
			require.NoError(t, err)
			gets := len(fake.Gets())
			value, _ := next(t, "pull_request", run.Ref)
			assert.Empty(t, value)
			assert.Len(t, fake.Gets(), gets)
		})

		t.Run("untick stops the release", func(t *testing.T) {
			webTick(t, session, repo, ref.ID, false, http.StatusSeeOther)
			unittest.AssertNotExistsBean(t, &secret_model.ReferenceTick{RepoID: repo.ID})
			gets := len(fake.Gets())
			dispatch(t, "feature")
			refused(t, "workflow_dispatch", "refs/heads/feature")
			assert.Len(t, fake.Gets(), gets)
		})
		assertNoSecretIn(t, 0, released)
	})
}

// Who may tick: a repository admin the repository's own references, only an organization owner or a site admin those
// of the organization, and never a credential that is not the user's own or is limited.
func TestActionsSecretReferenceTickPermissions(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		externalsecrettest.New(t)
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2}) // an owner of org3
		user4 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		repo := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{
			Files: forgery.MapFS{tickWorkflowPath: forgery.MapFile(tickWorkflow)},
		})
		forgery.EnableRepoUnits(t, repo, unit_model.TypeActions)
		conn := tickVaultGrant(t, "permissions", org3.ID, repo)
		own := tickReference(t, conn, 0, repo.ID, "DB", "db-password", "")
		orgRef := tickReference(t, conn, org3.ID, 0, "ORG_DB", "org-password", "")
		other := tickReference(t, tickVaultGrant(t, "permissions-other", user2.ID), user2.ID, 0, "MINE", "mine", "")

		ownerSession := loginUser(t, user2.Name)
		ownerToken := getTokenForLoggedInUser(t, ownerSession, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization)
		actionsTrustSetCollaborator(t, ownerToken, repo, user4, "admin")
		adminSession := loginUser(t, user4.Name) // a repository admin who is no organization owner
		adminToken := getTokenForLoggedInUser(t, adminSession, auth_model.AccessTokenScopeWriteRepository)
		user5 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 5})
		actionsTrustSetCollaborator(t, ownerToken, repo, user5, "write")
		writerToken := getUserToken(t, user5.Name, auth_model.AccessTokenScopeWriteRepository)
		siteAdminToken := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteRepository)

		apiURL := fmt.Sprintf("/api/v1/repos/%s/actions/secret_reference_ticks", repo.FullName())
		apiTick := func(t *testing.T, method, tok string, secretID int64, status int) {
			t.Helper()
			MakeRequest(t, NewRequestWithJSON(t, method, apiURL, &api.SecretReferenceTickOption{Workflow: tickWorkflowPath, Job: "job1", SecretID: secretID}).AddTokenAuth(tok), status)
		}
		has := func(secretID int64) bool {
			return unittest.BeanExists(t, &secret_model.ReferenceTick{RepoID: repo.ID, SecretID: secretID})
		}
		since := auditSinceID(t)

		t.Run("a repository admin ticks the repository's own reference", func(t *testing.T) {
			page := adminSession.MakeRequest(t, NewRequest(t, "GET", repo.Link()+"/settings/actions/secrets"), http.StatusOK).Body.String()
			assert.Contains(t, page, `id="key-vault-access"`)
			assert.Contains(t, page, tickWorkflowPath)
			webTick(t, adminSession, repo, own.ID, true, http.StatusSeeOther)
			tick := unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceTick{RepoID: repo.ID, SecretID: own.ID})
			assert.Equal(t, user4.ID, tick.TickedBy)
			assert.Equal(t, "job1", tick.JobID)
			apiTick(t, "DELETE", adminToken, own.ID, http.StatusNoContent)
			assert.False(t, has(own.ID))
			apiTick(t, "DELETE", adminToken, own.ID, http.StatusNotFound)
			apiTick(t, "PUT", adminToken, own.ID, http.StatusNoContent)
			assert.True(t, has(own.ID))

			var list []*api.SecretReferenceTick
			DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", apiURL).AddTokenAuth(adminToken), http.StatusOK), &list)
			require.Len(t, list, 1)
			assert.Equal(t, tickWorkflowPath, list[0].Workflow)
			assert.Equal(t, "job1", list[0].Job)
			assert.Equal(t, own.ID, list[0].SecretID)
			assert.Equal(t, user4.ID, list[0].TickedByID)
		})

		t.Run("a repository admin can't tick the organization's reference", func(t *testing.T) {
			webTick(t, adminSession, repo, orgRef.ID, true, http.StatusForbidden)
			apiTick(t, "PUT", adminToken, orgRef.ID, http.StatusForbidden)
			assert.False(t, has(orgRef.ID))
		})

		t.Run("an organization owner or a site admin ticks the organization's reference", func(t *testing.T) {
			webTick(t, ownerSession, repo, orgRef.ID, true, http.StatusSeeOther)
			assert.True(t, has(orgRef.ID))
			// anyone who administers the repository takes a tick away
			apiTick(t, "DELETE", adminToken, orgRef.ID, http.StatusNoContent)
			assert.False(t, has(orgRef.ID))
			apiTick(t, "PUT", ownerToken, orgRef.ID, http.StatusNoContent)
			assert.True(t, has(orgRef.ID))
			apiTick(t, "DELETE", ownerToken, orgRef.ID, http.StatusNoContent)
			apiTick(t, "PUT", siteAdminToken, orgRef.ID, http.StatusNoContent)
			assert.True(t, has(orgRef.ID))
		})

		t.Run("what the repository can't use, and jobs that don't exist", func(t *testing.T) {
			apiTick(t, "PUT", ownerToken, other.ID, http.StatusNotFound)
			webTick(t, ownerSession, repo, other.ID, true, http.StatusNotFound)
			MakeRequest(t, NewRequestWithJSON(t, "PUT", apiURL, &api.SecretReferenceTickOption{Workflow: tickWorkflowPath, Job: "nope", SecretID: own.ID}).AddTokenAuth(ownerToken), http.StatusNotFound)
			MakeRequest(t, NewRequestWithJSON(t, "PUT", apiURL, &api.SecretReferenceTickOption{Workflow: ".forgejo/workflows/nope.yml", Job: "job1", SecretID: own.ID}).AddTokenAuth(ownerToken), http.StatusNotFound)
			assert.False(t, has(other.ID))
		})

		t.Run("limited and delegated credentials are refused", func(t *testing.T) {
			apiTick(t, "DELETE", ownerToken, own.ID, http.StatusNoContent)
			apiTick(t, "PUT", writerToken, own.ID, http.StatusForbidden)
			apiTick(t, "PUT", getUserToken(t, user2.Name, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopePublicOnly), own.ID, http.StatusForbidden)

			var limited api.AccessToken
			req := NewRequestWithJSON(t, "POST", "/api/v1/users/user2/tokens", api.CreateAccessTokenOption{
				Name: "tick-one-repo", Scopes: []string{"write:repository"}, Repositories: []*api.RepoTargetOption{{Owner: repo.OwnerName, Name: repo.Name}},
			}).AddBasicAuth("user2")
			DecodeJSON(t, MakeRequest(t, req, http.StatusCreated), &limited)
			apiTick(t, "PUT", limited.Token, own.ID, http.StatusForbidden)

			apiTick(t, "PUT", createOAuth2Token(t, loginUser(t, user2.Name), []auth_model.AccessTokenScope{auth_model.AccessTokenScopeWriteRepository}), own.ID, http.StatusForbidden)
			ait := newAITester(t)
			defer ait.close()
			apiTick(t, "PUT", ait.signedJWT(), own.ID, http.StatusForbidden)
			assert.False(t, has(own.ID))
			// nor do they untick
			apiTick(t, "DELETE", ait.signedJWT(), orgRef.ID, http.StatusForbidden)
			assert.True(t, has(orgRef.ID))
			apiTick(t, "PUT", ownerToken, own.ID, http.StatusNoContent)
		})

		t.Run("audit", func(t *testing.T) {
			ticked := auditActions(t, since, "repo.actions_secret.ticked")
			require.Len(t, ticked, 6)
			data := auditData(t, ticked[0])
			assert.Equal(t, tickWorkflowPath, data["workflow"])
			assert.Equal(t, "job1", data["job"])
			assert.Equal(t, "repo", data["level"])
			assert.NotContains(t, data, "blob")
			assert.Equal(t, repo.ID, ticked[0].RepoID)
			assert.Equal(t, "org", auditData(t, ticked[2])["level"])
			assert.Len(t, auditActions(t, since, "repo.actions_secret.unticked"), 4)
		})

		t.Run("the organization's page lists the repositories and unticks", func(t *testing.T) {
			link := "/org/org3/settings/actions/secrets"
			assert.Contains(t, ownerSession.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK).Body.String(), repo.FullName())
			tick := unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceTick{RepoID: repo.ID, SecretID: orgRef.ID})
			repoTick := unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceTick{RepoID: repo.ID, SecretID: own.ID})
			// only a tick of one of the organization's references
			ownerSession.MakeRequest(t, NewRequestWithValues(t, "POST", link+"/tick", map[string]string{"tick_id": fmt.Sprint(repoTick.ID)}), http.StatusNotFound)
			adminSession.MakeRequest(t, NewRequestWithValues(t, "POST", link+"/tick", map[string]string{"tick_id": fmt.Sprint(tick.ID)}), http.StatusNotFound)
			assert.True(t, has(orgRef.ID))
			ownerSession.MakeRequest(t, NewRequestWithValues(t, "POST", link+"/tick", map[string]string{"tick_id": fmt.Sprint(tick.ID)}), http.StatusSeeOther)
			assert.False(t, has(orgRef.ID))
			assert.True(t, has(own.ID))
		})

		t.Run("ticks go with what they name", func(t *testing.T) {
			apiTick(t, "PUT", ownerToken, orgRef.ID, http.StatusNoContent)
			// the repository leaves the organization: the tick of the organization's reference goes, its own stays
			ownerSession.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/settings", map[string]string{
				"action": "transfer", "repo_name": repo.FullName(), "new_owner_name": user2.Name,
			}), http.StatusSeeOther)
			moved := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
			require.Equal(t, user2.ID, moved.OwnerID)
			assert.False(t, has(orgRef.ID))
			assert.True(t, has(own.ID))

			// a deleted reference takes its ticks along
			ownerSession.MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("%s/settings/actions/secrets/%d/delete", moved.Link(), own.ID)), http.StatusOK)
			unittest.AssertNotExistsBean(t, &secret_model.Secret{ID: own.ID})
			assert.False(t, has(own.ID))

			// and so does a deleted repository
			again := tickReference(t, tickVaultGrant(t, "permissions-moved", user2.ID, moved), 0, moved.ID, "DB", "db-password", "")
			webTick(t, ownerSession, moved, again.ID, true, http.StatusSeeOther)
			require.True(t, has(again.ID))
			ownerSession.MakeRequest(t, NewRequestWithValues(t, "POST", moved.Link()+"/settings", map[string]string{
				"action": "delete", "repo_name": moved.FullName(),
			}), http.StatusSeeOther)
			unittest.AssertNotExistsBean(t, &secret_model.ReferenceTick{RepoID: repo.ID})
		})
	})
}

// A reference has a type: a username and password give two secrets, a file or an SSH key is downloaded by the job.
func TestActionsSecretReferenceTypes(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		fake := externalsecrettest.New(t)
		fake.Set("registry", "", `{"username":"deployer","password":"pw-from-vault-1234"}`)
		fake.Set("deploy-key", "", "-----BEGIN OPENSSH PRIVATE KEY-----\r\nkey-from-vault\r\n-----END OPENSSH PRIVATE KEY-----")
		fake.Set("kubeconfig", "", "apiVersion: v1\nfile-from-vault\n")
		fake.Set("broken", "", `{"username":"only-a-name-from-vault"`)

		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		repo := createFetchTaskTestRepository(t, user2, "uses-db.yml", `on:
  workflow_dispatch:
jobs:
  job1:
    runs-on: ubuntu-latest
    steps:
      - run: echo ${{ secrets.REGISTRY_USERNAME }} ${{ secrets.REGISTRY_PASSWORD }}
  job2:
    runs-on: ubuntu-latest
    steps:
      - run: echo ${{ secrets.BROKEN_PASSWORD }}
`)
		conn := tickVaultGrant(t, "types", user2.ID, repo)
		session := loginUser(t, user2.Name)
		link := repo.Link() + "/settings/actions/secrets"
		grant := unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceGrant{ConnectionID: conn.ID, RepoID: repo.ID})

		// the page stores the type
		session.MakeRequest(t, NewRequestWithValues(t, "POST", link, map[string]string{
			"name": "REGISTRY", "grant_id": fmt.Sprint(grant.ID), "ref_name": "registry", "ref_type": secret_model.TypeUsernamePassword,
		}), http.StatusOK)
		registry := unittest.AssertExistsAndLoadBean(t, &secret_model.Secret{RepoID: repo.ID, Name: "REGISTRY"})
		require.Equal(t, secret_model.TypeUsernamePassword, registry.Reference.Type)
		session.MakeRequest(t, NewRequestWithValues(t, "POST", link, map[string]string{
			"name": "ODD", "grant_id": fmt.Sprint(grant.ID), "ref_name": "registry", "ref_type": "certificate",
		}), http.StatusBadRequest)
		assert.Contains(t, session.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK).Body.String(), "Username and password")

		key := tickReference(t, conn, 0, repo.ID, "DEPLOY_KEY", "deploy-key", secret_model.TypeSSHKey)
		file := tickReference(t, conn, 0, repo.ID, "KUBECONFIG", "kubeconfig", secret_model.TypeFile)
		broken := tickReference(t, conn, 0, repo.ID, "BROKEN", "broken", secret_model.TypeUsernamePassword)
		tick := func(t *testing.T, job string, s *secret_model.Secret, on bool) {
			t.Helper()
			session.MakeRequest(t, NewRequestWithValues(t, "POST", link+"/tick", map[string]string{
				"workflow": tickWorkflowPath, "job": job, "secret_id": fmt.Sprint(s.ID), "on": fmt.Sprint(on),
			}), http.StatusSeeOther)
		}
		tick(t, "job1", registry, true)
		tick(t, "job2", broken, true)

		runner := newMockRunner()
		runner.registerAsRepoRunner(t, user2.Name, repo.Name, "mock-runner", []string{"ubuntu-latest"})
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
		MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/%s/actions/workflows/uses-db.yml/dispatches", repo.FullName()),
			&api.DispatchWorkflowOption{Ref: "main"}).AddTokenAuth(token), http.StatusNoContent)

		// job1 gets the two values (the runner masks every secret); job2's value is no username and password: it fails
		task := runner.fetchTask(t)
		assert.Equal(t, "deployer", task.Secrets["REGISTRY_USERNAME"])
		assert.Equal(t, "pw-from-vault-1234", task.Secrets["REGISTRY_PASSWORD"])
		assert.NotContains(t, task.Secrets, "REGISTRY")
		assert.NotContains(t, task.Secrets, "DEPLOY_KEY", "a file is only downloaded")
		assert.NotContains(t, task.Secrets, "KUBECONFIG")
		for _, v := range task.Secrets {
			assert.NotContains(t, v, "from-vault-1234\"")
			assert.NotContains(t, v, "key-from-vault")
		}
		assert.Nil(t, runner.maybeFetchTask(t))
		var job2 actions_model.ActionRunJob
		has, err := db.GetEngine(t.Context()).Where("repo_id = ? AND job_id = ?", repo.ID, "job2").Get(&job2)
		require.NoError(t, err)
		require.True(t, has)
		require.Equal(t, actions_model.StatusFailure, job2.Status)
		log := taskLog(t, job2.TaskID)
		assert.Contains(t, log, "Key vault secret 1 of this job, a repository secret, could not be read: its value is not a JSON object with \"username\" and \"password\". The job's ticked cells")
		assert.NotContains(t, log, "only-a-name-from-vault")
		assert.NotContains(t, log, "BROKEN", "a public repository's log doesn't name the secret")

		jobToken := task.Secrets["FORGEJO_TOKEN"]
		download := func(t *testing.T, name string, status int) string {
			t.Helper()
			return MakeRequest(t, NewRequest(t, "GET", "/api/v1/actions/secure_files/"+name).AddTokenAuth(jobToken), status).Body.String()
		}

		t.Run("download", func(t *testing.T) {
			gets := len(fake.Gets())
			assert.NotContains(t, download(t, "DEPLOY_KEY", http.StatusForbidden), "key-from-vault")
			download(t, "KUBECONFIG", http.StatusForbidden)
			assert.Len(t, fake.Gets(), gets, "without a tick the vault is not asked")
			download(t, "REGISTRY", http.StatusNotFound) // not a file
			download(t, "NOPE", http.StatusNotFound)

			tick(t, "job1", key, true)
			tick(t, "job1", file, true)
			assert.Equal(t, "-----BEGIN OPENSSH PRIVATE KEY-----\nkey-from-vault\n-----END OPENSSH PRIVATE KEY-----\n", download(t, "DEPLOY_KEY", http.StatusOK),
				"an SSH key gets Unix line ends and a last line break")
			assert.Equal(t, "apiVersion: v1\nfile-from-vault\n", download(t, "kubeconfig", http.StatusOK))

			// the job's permissions must allow secure files
			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE action_task SET token_permissions = ? WHERE id = ?", actions_model.TokenPermissions{}.Encode(), task.Id)
			require.NoError(t, err)
			download(t, "DEPLOY_KEY", http.StatusForbidden)
			download(t, "KUBECONFIG", http.StatusForbidden)
			_, err = db.GetEngine(db.DefaultContext).Exec("UPDATE action_task SET token_permissions = '' WHERE id = ?", task.Id)
			require.NoError(t, err)

			tick(t, "job1", key, false)
			download(t, "DEPLOY_KEY", http.StatusForbidden)
			download(t, "KUBECONFIG", http.StatusOK)
		})

		// a job reads each key vault file a few times at most, so that it can't keep its owner's lookups busy
		t.Run("download limit", func(t *testing.T) {
			count := func() (n int) {
				for _, get := range fake.Gets() {
					if strings.HasPrefix(get, "kubeconfig") {
						n++
					}
				}
				return n
			}
			require.Equal(t, 2, count())
			for range actions_service.MaxReferenceDownloadsPerTask - 2 {
				download(t, "KUBECONFIG", http.StatusOK)
			}
			assert.NotContains(t, download(t, "KUBECONFIG", http.StatusTooManyRequests), "file-from-vault")
			download(t, "KUBECONFIG", http.StatusTooManyRequests)
			assert.Equal(t, actions_service.MaxReferenceDownloadsPerTask, count(), "the vault is not asked again")
		})
		assertNoSecretIn(t, 0, "pw-from-vault-1234", "key-from-vault", "file-from-vault", "only-a-name-from-vault")
	})
}

// A reference of a repository needs a grant to that repository: with a grant to its organization or its project a
// repository admin makes none, and one that exists with only such a grant is not read.
func TestActionsSecretReferenceGrantLevels(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		fake := externalsecrettest.New(t)
		fake.Set("db-password", "", "hunter2-from-vault")
		ctx := audit_model.WithSystem(t.Context(), "test")
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2}) // an owner of org3
		user4 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		group, err := repo_model.CreateRepoGroup(ctx, org3, "vaulted", "")
		require.NoError(t, err)
		inProject, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{Name: "in-project", GroupID: group.ID})
		require.NoError(t, err)
		atRoot := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{
			Files: forgery.MapFS{tickWorkflowPath: forgery.MapFile(tickWorkflow)},
		})
		forgery.EnableRepoUnits(t, atRoot, unit_model.TypeActions)
		forgery.EnableRepoUnits(t, inProject, unit_model.TypeActions)

		conn := tickVaultGrant(t, "levels", org3.ID)
		orgGrant := unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceGrant{ConnectionID: conn.ID})
		projectGrant := &secret_model.ReferenceGrant{ConnectionID: conn.ID, Vault: tickVault, SecretPattern: "*", OwnerID: org3.ID, GroupID: group.ID}
		require.NoError(t, secret_model.InsertGrant(ctx, projectGrant))

		ownerSession := loginUser(t, user2.Name)
		ownerToken := getTokenForLoggedInUser(t, ownerSession, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization)
		actionsTrustSetCollaborator(t, ownerToken, atRoot, user4, "admin")
		actionsTrustSetCollaborator(t, ownerToken, inProject, user4, "admin")
		adminSession := loginUser(t, user4.Name) // a repository admin who is no organization owner

		create := func(t *testing.T, session *TestSession, repo *repo_model.Repository, grant *secret_model.ReferenceGrant, status int) string {
			t.Helper()
			return session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/settings/actions/secrets", map[string]string{
				"name": "DB", "grant_id": fmt.Sprint(grant.ID), "ref_name": "db-password",
			}), status).Body.String()
		}
		for _, session := range []*TestSession{adminSession, ownerSession} { // an organization owner neither: the level decides
			assert.Contains(t, create(t, session, atRoot, orgGrant, http.StatusBadRequest), "No grant allows")
			assert.Contains(t, create(t, session, inProject, orgGrant, http.StatusBadRequest), "No grant allows")
			assert.Contains(t, create(t, session, inProject, projectGrant, http.StatusBadRequest), "No grant allows")
		}
		unittest.AssertNotExistsBean(t, &secret_model.Secret{RepoID: atRoot.ID})
		unittest.AssertNotExistsBean(t, &secret_model.Secret{RepoID: inProject.ID})
		// and the page offers neither grant
		for _, repo := range []*repo_model.Repository{atRoot, inProject} {
			assert.NotContains(t, adminSession.MakeRequest(t, NewRequest(t, "GET", repo.Link()+"/settings/actions/secrets"), http.StatusOK).Body.String(), "add-secret-reference-modal")
		}

		// the organization's and the project's own references are made with them, by an owner
		ownerSession.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/actions/secrets", map[string]string{
			"name": "ORG_DB", "grant_id": fmt.Sprint(orgGrant.ID), "ref_name": "db-password",
		}), http.StatusOK)
		unittest.AssertExistsAndLoadBean(t, &secret_model.Secret{OwnerID: org3.ID, Name: "ORG_DB"})
		ownerSession.MakeRequest(t, NewRequestWithValues(t, "POST", fmt.Sprintf("/org/org3/groups/%d/settings/secrets", group.ID), map[string]string{
			"name": "PROJECT_DB", "grant_id": fmt.Sprint(projectGrant.ID), "ref_name": "db-password",
		}), http.StatusOK)
		unittest.AssertExistsAndLoadBean(t, &secret_model.Secret{OwnerID: org3.ID, GroupID: group.ID, Name: "PROJECT_DB"})

		// with a grant to the repository, its admin makes the reference
		repoGrant := &secret_model.ReferenceGrant{ConnectionID: conn.ID, Vault: tickVault, SecretPattern: "*", OwnerID: org3.ID, RepoID: atRoot.ID}
		require.NoError(t, secret_model.InsertGrant(ctx, repoGrant))
		create(t, adminSession, atRoot, repoGrant, http.StatusOK)
		ref := unittest.AssertExistsAndLoadBean(t, &secret_model.Secret{RepoID: atRoot.ID, Name: "DB"})

		// a reference of the repository that is left with only the organization's grant is not read: the job fails
		webTick(t, adminSession, atRoot, ref.ID, true, http.StatusSeeOther)
		require.NoError(t, secret_model.DeleteGrant(ctx, repoGrant.ID))
		runner := newMockRunner()
		var registration struct {
			Token string `json:"token"`
		}
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/repos/%s/actions/runners/registration-token", atRoot.FullName())).AddTokenAuth(ownerToken), http.StatusOK), &registration)
		runner.doRegister(t, "mock-runner", registration.Token, []string{"ubuntu-latest"})
		assert.Nil(t, runner.maybeFetchTask(t))
		var job actions_model.ActionRunJob
		has, err := db.GetEngine(ctx).Where("repo_id = ?", atRoot.ID).Get(&job)
		require.NoError(t, err)
		require.True(t, has)
		assert.Equal(t, actions_model.StatusFailure, job.Status)
		log := taskLog(t, job.TaskID)
		assert.Contains(t, log, "no grant allows this reference here")
		assert.NotContains(t, log, "DB")
		assert.Empty(t, fake.Gets(), "the vault is not asked")
	})
}
