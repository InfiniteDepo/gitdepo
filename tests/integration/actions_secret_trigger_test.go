// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	actions_model "forgejo.org/models/actions"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	unit_model "forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	repo_module "forgejo.org/modules/repository"
	api "forgejo.org/modules/structs"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/services/externalsecret/externalsecrettest"
	"forgejo.org/services/forms"
	pull_service "forgejo.org/services/pull"
	repo_service "forgejo.org/services/repository"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests"
	"forgejo.org/tests/forgery"

	runnerv1 "code.forgejo.org/forgejo/actions-proto/runner/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// triggerWorkflow is the workflow file of TestActionsSecretReferenceTriggers: its one job reads the reference DB.
const triggerWorkflow = `on:
  pull_request:
    types: [closed]
  pull_request_review:
  issue_comment:
  release:
  workflow_dispatch:
jobs:
  job1:
    runs-on: ubuntu-latest
    steps:
      - run: echo ${{ secrets.DB }}
`

// The release rule by who starts a run: only someone who can write the code of the repository now, never a job token;
// and a review runs as a run of its pull request.
func TestActionsSecretReferenceTriggers(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		fake := externalsecrettest.New(t)
		fake.Set("db-password", "", "hunter2-from-vault")
		const released = "hunter2-from-vault"
		ctx := t.Context()

		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		writer, reader, stranger := forgery.CreateUser(t, nil), forgery.CreateUser(t, nil), forgery.CreateUser(t, nil)
		tokenOf := func(user *user_model.User) string {
			return getTokenForLoggedInUser(t, loginUser(t, user.Name),
				auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteIssue, auth_model.AccessTokenScopeWriteOrganization)
		}
		token2 := tokenOf(user2)

		// setup makes a repository of owner with the workflow, the reference ticked for its job, and a runner
		setup := func(t *testing.T, owner *user_model.User, name string) (*repo_model.Repository, *mockRunner) {
			repo := forgery.CreateRepository(t, owner, &forgery.CreateRepositoryOptions{Name: name, Files: forgery.FilesInit{}})
			forgery.EnableRepoUnits(t, repo, unit_model.TypeCode, unit_model.TypePullRequests, unit_model.TypeIssues, unit_model.TypeReleases)
			forgery.EnableRepoUnit(t, repo, unit_model.TypeActions, nil)
			_, err := files_service.ChangeRepoFiles(git.DefaultContext, repo, user2, &files_service.ChangeRepoFilesOptions{
				Files:     []*files_service.ChangeRepoFile{{Operation: "create", TreePath: ".forgejo/workflows/uses-db.yml", ContentReader: strings.NewReader(triggerWorkflow)}},
				OldBranch: "main", NewBranch: "main", Message: "workflow",
			})
			require.NoError(t, err)
			ref := tickReference(t, tickVaultGrant(t, name, owner.ID, repo), 0, repo.ID, "DB", "db-password", "")
			require.NoError(t, db.Insert(ctx, &secret_model.ReferenceTick{RepoID: repo.ID, WorkflowPath: tickWorkflowPath, JobID: "job1", SecretID: ref.ID, TickedBy: user2.ID}))
			runner := newMockRunner()
			var registration struct {
				Token string `json:"token"`
			}
			DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/repos/%s/actions/runners/registration-token", repo.FullName())).AddTokenAuth(token2), http.StatusOK), &registration)
			runner.doRegister(t, "mock-runner-"+name, registration.Token, []string{"ubuntu-latest"})
			removeRegistrationTokenOnCleanup(t, registration.Token)
			return repo, runner
		}
		// next is the one waiting job of the runner's repository: it returns what the job got for DB, and its run
		next := func(t *testing.T, runner *mockRunner, event string) (string, bool, *actions_model.ActionRun, *runnerv1.Task) {
			t.Helper()
			task := runner.fetchTask(t)
			stored := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: task.Id})
			job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{ID: stored.JobID})
			run := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: job.RunID})
			require.Equal(t, event, run.TriggerEvent)
			value, has := task.Secrets["DB"]
			return value, has, run, task
		}
		refused := func(t *testing.T, runner *mockRunner, event string) *actions_model.ActionRun {
			t.Helper()
			gets := len(fake.Gets())
			value, has, run, task := next(t, runner, event)
			assert.True(t, has)
			assert.Empty(t, value)
			assert.Contains(t, taskLog(t, task.Id), actions_service.NotReleasedNotice(1, 0, 0))
			assert.Len(t, fake.Gets(), gets, "the vault is not asked")
			return run
		}
		// pull opens a pull request of poster from the branch of head (the repository itself, or a fork) with one change
		pull := func(t *testing.T, repo, head *repo_model.Repository, poster *user_model.User, branch string) *issues_model.PullRequest {
			t.Helper()
			_, err := files_service.ChangeRepoFiles(git.DefaultContext, head, poster, &files_service.ChangeRepoFilesOptions{
				Files:     []*files_service.ChangeRepoFile{{Operation: "create", TreePath: branch + ".txt", ContentReader: strings.NewReader(branch)}},
				OldBranch: "main", NewBranch: branch, Message: "change " + branch,
			})
			require.NoError(t, err)
			pr := &issues_model.PullRequest{
				HeadRepoID: head.ID, BaseRepoID: repo.ID, HeadBranch: branch, BaseBranch: "main", HeadRepo: head, BaseRepo: repo, Type: issues_model.PullRequestGitea,
			}
			require.NoError(t, pull_service.NewPullRequest(git.DefaultContext, repo,
				&issues_model.Issue{RepoID: repo.ID, Title: branch, PosterID: poster.ID, Poster: poster, IsPull: true}, nil, nil, pr, nil))
			return pr
		}
		review := func(t *testing.T, repo *repo_model.Repository, pr *issues_model.PullRequest, token string, event api.ReviewStateType) {
			t.Helper()
			MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/%s/pulls/%d/reviews", repo.FullName(), pr.Index),
				&api.CreatePullReviewOptions{Event: event, Body: "a review"}).AddTokenAuth(token), http.StatusOK)
		}
		head := func(t *testing.T, repo *repo_model.Repository, pr *issues_model.PullRequest) string {
			t.Helper()
			sha, err := issues_model.PullHeadCommitID(ctx, pr)
			require.NoError(t, err)
			return sha
		}

		repo, runner := setup(t, user2, "trigger-rule")
		require.NoError(t, repo_module.AddCollaborator(ctx, repo, writer, perm.AccessModeWrite))
		require.NoError(t, repo_module.AddCollaborator(ctx, repo, reader, perm.AccessModeRead))
		writerToken, readerToken, strangerToken := tokenOf(writer), tokenOf(reader), tokenOf(stranger)

		t.Run("a review of a pull request of the repository itself", func(t *testing.T) {
			pr := pull(t, repo, repo, user2, "own-branch")
			for _, event := range []api.ReviewStateType{api.ReviewStateComment, api.ReviewStateApproved} {
				review(t, repo, pr, writerToken, event)
				value, _, run, _ := next(t, runner, "pull_request_review")
				assert.Equal(t, released, value, event)
				assert.Equal(t, head(t, repo, pr), run.Ref, "its ref is the commit that was reviewed")
				assert.Equal(t, pr.ID, run.PullRequestID)
				assert.False(t, run.IsForkPullRequest)
				assert.False(t, run.NeedApproval)
			}
			// a reviewer who can't write the code starts no run that gets it
			review(t, repo, pr, readerToken, api.ReviewStateComment)
			refused(t, runner, "pull_request_review")

			// merged and closed: the run's ref is the merge commit
			MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/%s/pulls/%d/merge", repo.FullName(), pr.Index),
				&forms.MergePullRequestForm{Do: "merge"}).AddTokenAuth(token2), http.StatusOK)
			value, _, run, _ := next(t, runner, "pull_request")
			assert.Equal(t, released, value)
			assert.Equal(t, unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID}).MergedCommitID, run.Ref)
		})

		t.Run("a review of a pull request from a fork", func(t *testing.T) {
			fork, err := repo_service.ForkRepositoryAndUpdates(git.DefaultContext, stranger, stranger, repo_service.ForkRepoOptions{BaseRepo: repo, Name: "trigger-fork"})
			require.NoError(t, err)
			pr := pull(t, repo, fork, stranger, "fork-branch")
			runs := func() []*actions_model.ActionRun {
				var runs []*actions_model.ActionRun
				require.NoError(t, db.GetEngine(ctx).Where("repo_id = ? AND pull_request_id = ?", repo.ID, pr.ID).Asc("id").Find(&runs))
				return runs
			}
			require.Empty(t, runs())

			// by someone the repository doesn't trust: the run waits for an approval, like the pull request's own runs
			for i, event := range []api.ReviewStateType{api.ReviewStateComment, api.ReviewStateApproved} {
				review(t, repo, pr, readerToken, event)
				all := runs()
				require.Len(t, all, i+1, event)
				run := all[i]
				assert.True(t, run.IsForkPullRequest, event)
				assert.True(t, run.NeedApproval, event)
				assert.Equal(t, actions_model.StatusBlocked, run.Status, event)
				assert.Equal(t, head(t, repo, pr), run.Ref)
			}
			assert.Nil(t, runner.maybeFetchTask(t), "nothing runs before the approval")

			// by a maintainer: it runs at once, and as a run of the fork's pull request it gets no secrets
			review(t, repo, pr, token2, api.ReviewStateComment)
			gets := len(fake.Gets())
			_, has, run, _ := next(t, runner, "pull_request_review")
			assert.False(t, has, "no secret of the repository")
			assert.True(t, run.IsForkPullRequest)
			assert.Len(t, fake.Gets(), gets)
		})

		// the base branch of a closed pull request may be gone: a review still starts its run, from the reviewed commit
		t.Run("a review of a closed pull request without its base branch", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)() // fails on an error in the log
			fork := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{OwnerID: stranger.ID, Name: "trigger-fork"})
			closed := func(t *testing.T, head *repo_model.Repository, poster *user_model.User, name string) *issues_model.PullRequest {
				t.Helper()
				base := "base-of-" + name
				MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/%s/branches", repo.FullName()),
					&api.CreateBranchRepoOption{BranchName: base, OldRefName: "main"}).AddTokenAuth(token2), http.StatusCreated)
				pr := pull(t, repo, head, poster, name)
				_, err := db.GetEngine(ctx).ID(pr.ID).Cols("base_branch").Update(&issues_model.PullRequest{BaseBranch: base})
				require.NoError(t, err)
				state := "closed"
				MakeRequest(t, NewRequestWithJSON(t, "PATCH", fmt.Sprintf("/api/v1/repos/%s/pulls/%d", repo.FullName(), pr.Index),
					&api.EditPullRequestOption{State: &state}).AddTokenAuth(token2), http.StatusCreated)
				MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("/api/v1/repos/%s/branches/%s", repo.FullName(), base)).AddTokenAuth(token2), http.StatusNoContent)
				return pr
			}

			pr := closed(t, repo, user2, "closed-own")
			next(t, runner, "pull_request") // the run of closing it
			review(t, repo, pr, writerToken, api.ReviewStateComment)
			value, _, run, _ := next(t, runner, "pull_request_review")
			assert.Equal(t, released, value)
			assert.Equal(t, pr.ID, run.PullRequestID)

			// one from a fork keeps its rules
			pr = closed(t, fork, stranger, "closed-fork")
			next(t, runner, "pull_request") // closed by a maintainer
			review(t, repo, pr, readerToken, api.ReviewStateComment)
			var forkRuns []*actions_model.ActionRun
			require.NoError(t, db.GetEngine(ctx).Where("repo_id = ? AND pull_request_id = ? AND trigger_event = ?", repo.ID, pr.ID, "pull_request_review").Find(&forkRuns))
			require.Len(t, forkRuns, 1)
			assert.True(t, forkRuns[0].IsForkPullRequest)
			assert.True(t, forkRuns[0].NeedApproval)
			assert.Nil(t, runner.maybeFetchTask(t), "nothing runs before the approval")
		})

		t.Run("a comment", func(t *testing.T) {
			var issue api.Issue
			DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/%s/issues", repo.FullName()),
				&api.CreateIssueOption{Title: "an issue"}).AddTokenAuth(strangerToken), http.StatusCreated), &issue)
			comment := func(token string) {
				MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/%s/issues/%d/comments", repo.FullName(), issue.Index),
					&api.CreateIssueCommentOption{Body: "a comment"}).AddTokenAuth(token), http.StatusCreated)
			}
			comment(strangerToken)
			run := refused(t, runner, "issue_comment")
			assert.Equal(t, stranger.ID, run.TriggerUserID)
			comment(readerToken)
			refused(t, runner, "issue_comment")

			comment(writerToken)
			value, _, _, _ := next(t, runner, "issue_comment")
			assert.Equal(t, released, value, "by someone who can write the code")
		})

		t.Run("a run a job token starts", func(t *testing.T) {
			dispatch := func(token string) {
				MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/%s/actions/workflows/uses-db.yml/dispatches", repo.FullName()),
					&api.DispatchWorkflowOption{Ref: "main"}).AddTokenAuth(token), http.StatusNoContent)
			}
			dispatch(writerToken)
			value, _, _, task := next(t, runner, "workflow_dispatch")
			require.Equal(t, released, value)

			dispatch(task.Secrets["FORGEJO_TOKEN"])
			run := refused(t, runner, "workflow_dispatch")
			assert.EqualValues(t, user_model.ActionsUserID, run.TriggerUserID)
		})

		// in an organization, a team can write releases without writing code: its tag of a commit it chose gets nothing
		t.Run("a release by someone who can't write the code", func(t *testing.T) {
			orgRepo, orgRunner := setup(t, org3, "trigger-rule-org")
			var team api.Team
			DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/orgs/"+org3.Name+"/teams", &api.CreateTeamOption{
				Name: "releasers", Permission: "read", IncludesAllRepositories: true,
				UnitsMap: map[string]string{"repo.code": "read", "repo.pulls": "read", "repo.releases": "write", "repo.actions": "read"},
			}).AddTokenAuth(token2), http.StatusCreated), &team)
			MakeRequest(t, NewRequest(t, "PUT", fmt.Sprintf("/api/v1/teams/%d/members/%s", team.ID, reader.Name)).AddTokenAuth(token2), http.StatusNoContent)

			// a commit of the releaser that only a pull request holds
			fork, err := repo_service.ForkRepositoryAndUpdates(git.DefaultContext, reader, reader, repo_service.ForkRepoOptions{BaseRepo: orgRepo, Name: "trigger-org-fork"})
			require.NoError(t, err)
			pr := pull(t, orgRepo, fork, reader, "from-releaser")
			MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/%s/releases", orgRepo.FullName()),
				&api.CreateReleaseOption{TagName: "v-of-pull", Target: head(t, orgRepo, pr)}).AddTokenAuth(readerToken), http.StatusUnprocessableEntity)
			// a release of the default branch by the releaser
			createNewReleaseUsingAPI(t, readerToken, org3, orgRepo, "v-by-releaser", "main", "a release", "")
			run := refused(t, orgRunner, "release")
			assert.Equal(t, "refs/tags/v-by-releaser", run.Ref)
			assert.Equal(t, reader.ID, run.TriggerUserID)
			assert.False(t, run.IsForkPullRequest)

			// the same by an owner of the organization
			createNewReleaseUsingAPI(t, token2, org3, orgRepo, "v-by-owner", "main", "a release", "")
			value, _, _, _ := next(t, orgRunner, "release")
			assert.Equal(t, released, value)
		})
		assertNoSecretIn(t, 0, released)
	})
}
