// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	actions_model "forgejo.org/models/actions"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	unit_model "forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/gitrepo"
	repo_module "forgejo.org/modules/repository"
	api "forgejo.org/modules/structs"
	actions_service "forgejo.org/services/actions"
	pull_service "forgejo.org/services/pull"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func requiredWorkflowFile(marker string) string {
	return fmt.Sprintf(`name: licence
on: pull_request
jobs:
  check:
    runs-on: docker
    steps:
      - run: echo %s
`, marker)
}

// writeSourceFile writes a file to main of repo and returns the commit.
func writeSourceFile(t *testing.T, repo *repo_model.Repository, doer *user_model.User, op, treePath, content string) string {
	t.Helper()
	file := &files_service.ChangeRepoFile{Operation: op, TreePath: treePath, ContentReader: strings.NewReader(content)}
	if op == "update" {
		gitRepo, err := gitrepo.OpenRepository(db.DefaultContext, repo)
		require.NoError(t, err)
		defer gitRepo.Close()
		commit, err := gitRepo.GetBranchCommit("main")
		require.NoError(t, err)
		entry, err := commit.GetTreeEntryByPath(file.TreePath)
		require.NoError(t, err)
		file.SHA = entry.ID.String()
	}
	resp, err := files_service.ChangeRepoFiles(db.DefaultContext, repo, doer, &files_service.ChangeRepoFilesOptions{
		Files:   []*files_service.ChangeRepoFile{file},
		Message: "write " + treePath,
	})
	require.NoError(t, err)
	return resp.Commit.SHA
}

func writeRequiredWorkflowSource(t *testing.T, repo *repo_model.Repository, doer *user_model.User, op, marker string) string {
	t.Helper()
	return writeSourceFile(t, repo, doer, op, ".forgejo/workflows/licence.yml", requiredWorkflowFile(marker))
}

// waitForRequiredRun waits for the run cond describes: a push to a pull request notifies after its check, in a goroutine.
func waitForRequiredRun(t *testing.T, cond *actions_model.ActionRun) *actions_model.ActionRun {
	t.Helper()
	run := &actions_model.ActionRun{}
	require.Eventually(t, func() bool {
		*run = *cond
		has, err := db.GetEngine(db.DefaultContext).Get(run)
		return err == nil && has
	}, 10*time.Second, 50*time.Millisecond)
	return run
}

func setRequiredRunStatus(t *testing.T, run *actions_model.ActionRun, status actions_model.Status) {
	t.Helper()
	_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE action_run SET status = ? WHERE id = ?", status, run.ID)
	require.NoError(t, err)
}

// requiredChecks returns the required workflow checks of the pull request, read again from the database.
func requiredChecks(t *testing.T, prID int64) ([]*pull_service.RequiredWorkflowCheck, api.CommitStatusState) {
	t.Helper()
	pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: prID})
	checks, state, err := pull_service.RequiredWorkflowChecks(db.DefaultContext, pr)
	require.NoError(t, err)
	return checks, state
}

func TestActionsRequiredWorkflow(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user1 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1}) // site admin
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2}) // owner of org3
		user4 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4}) // member of org3, not an owner
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		session := loginUser(t, "user2")
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository)

		// the source is private and holds no workflow for its own pull requests to run
		src := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{Name: "ci-policies", Files: forgery.FilesInit{}, IsPrivate: true})
		pinned := writeRequiredWorkflowSource(t, src, user2, "create", "v1")
		writeSourceFile(t, src, user2, "create", ".forgejo/workflows/push-only.yml", strings.Replace(requiredWorkflowFile("x"), "on: pull_request", "on: push", 1))
		writeSourceFile(t, src, user2, "create", ".forgejo/workflows/local.yml", strings.Replace(requiredWorkflowFile("x"), "- run: echo x", "- uses: ./.forgejo/actions/lint", 1))
		srcAPI := "/api/v1/repos/org3/ci-policies"
		MakeRequest(t, NewRequestWithJSON(t, "POST", srcAPI+"/tags", api.CreateTagOption{TagName: "v1", Target: pinned}).AddTokenAuth(token), http.StatusCreated)
		MakeRequest(t, NewRequestWithJSON(t, "POST", srcAPI+"/branches", api.CreateBranchRepoOption{BranchName: "dual", OldRefName: "main"}).AddTokenAuth(token), http.StatusCreated)
		MakeRequest(t, NewRequestWithJSON(t, "POST", srcAPI+"/tags", api.CreateTagOption{TagName: "dual", Target: pinned}).AddTokenAuth(token), http.StatusCreated)

		// targets without workflows of their own; user4 administers them
		target := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{Name: "rw-target", Files: forgery.FilesInit{}})
		forgery.EnableRepoUnit(t, target, unit_model.TypeActions, nil)
		require.NoError(t, repo_module.AddCollaborator(db.DefaultContext, target, user4, perm.AccessModeAdmin))
		other := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{Name: "rw-other", Files: forgery.FilesInit{}})
		forgery.EnableRepoUnit(t, other, unit_model.TypeActions, nil)
		require.NoError(t, repo_module.AddCollaborator(db.DefaultContext, other, user4, perm.AccessModeAdmin))
		session4 := loginUser(t, "user4")
		token4 := getTokenForLoggedInUser(t, session4, auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository)

		link := "/api/v1/orgs/org3/actions/required_workflows"
		create := func(opt api.CreateRequiredWorkflowOption, status int) *api.RequiredWorkflow {
			t.Helper()
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", link, opt).AddTokenAuth(token), status)
			if status != http.StatusCreated {
				return nil
			}
			out := &api.RequiredWorkflow{}
			DecodeJSON(t, resp, out)
			return out
		}
		valid := api.CreateRequiredWorkflowOption{
			Name: "Licence", Repository: "ci-policies", Path: ".forgejo/workflows/licence.yml", Ref: pinned,
			Target: "selected", TargetRepositories: []string{"rw-target"}, BranchPatterns: []string{"main"},
		}

		t.Run("Create refusals", func(t *testing.T) {
			for name, change := range map[string]func(*api.CreateRequiredWorkflowOption){
				"missing ref":            func(o *api.CreateRequiredWorkflowOption) { o.Ref = "no-such-branch" },
				"missing file":           func(o *api.CreateRequiredWorkflowOption) { o.Path = ".forgejo/workflows/missing.yml" },
				"missing target":         func(o *api.CreateRequiredWorkflowOption) { o.TargetRepositories = []string{"no-such-repo"} },
				"source of another user": func(o *api.CreateRequiredWorkflowOption) { o.Repository = "repo1" },
				"glob in name":           func(o *api.CreateRequiredWorkflowOption) { o.Name = "Lic*" },
				"unknown target":         func(o *api.CreateRequiredWorkflowOption) { o.Target = "some" },
				"no pull_request":        func(o *api.CreateRequiredWorkflowOption) { o.Path = ".forgejo/workflows/push-only.yml" },
				"local action":           func(o *api.CreateRequiredWorkflowOption) { o.Path = ".forgejo/workflows/local.yml" },
				"branch and tag":         func(o *api.CreateRequiredWorkflowOption) { o.Ref = "dual" },
				"unprotected branch":     func(o *api.CreateRequiredWorkflowOption) { o.Ref = "main" },
			} {
				bad := valid
				change(&bad)
				t.Log(name)
				create(bad, http.StatusUnprocessableEntity)
			}
		})

		t.Run("Tokens limited to public or some repositories", func(t *testing.T) {
			publicOnly := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopePublicOnly)
			limited := createFineGrainedRepoAccessToken(t, "user2", []auth_model.AccessTokenScope{auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository}, []int64{src.ID})
			for _, tok := range []string{publicOnly, limited} {
				MakeRequest(t, NewRequest(t, "GET", link).AddTokenAuth(tok), http.StatusForbidden)
				MakeRequest(t, NewRequestWithJSON(t, "POST", link, valid).AddTokenAuth(tok), http.StatusForbidden)
			}
		})

		rw := create(valid, http.StatusCreated)
		assert.Equal(t, "Licence / * (required)", rw.CheckContext)
		assert.Equal(t, []string{"rw-target"}, rw.TargetRepositories)
		assert.Equal(t, "ci-policies", rw.Repository)
		assert.Equal(t, pinned, rw.Ref)
		create(valid, http.StatusConflict)

		var list []*api.RequiredWorkflow
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", link).AddTokenAuth(token), http.StatusOK), &list)
		require.Len(t, list, 1)
		assert.Equal(t, rw.ID, list[0].ID)

		t.Run("Repository admins can't remove it", func(t *testing.T) {
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("%s/%d", link, rw.ID)).AddTokenAuth(token4), http.StatusForbidden)
			session4.MakeRequest(t, NewRequest(t, "POST", "/org3/rw-target/actions/disable?workflow=licence.yml"), http.StatusOK)
			cfg := unittest.AssertExistsAndLoadBean(t, &repo_model.RepoUnit{RepoID: target.ID, Type: unit_model.TypeActions}).ActionsConfig()
			require.True(t, cfg.IsWorkflowDisabled("licence.yml"))
		})

		// a newer file on the branch doesn't change what the pinned commit runs
		writeRequiredWorkflowSource(t, src, user2, "update", "v2")

		// a pull request into main of the target runs it there, from the pinned commit, though the target has no
		// workflows and its admin disabled one of that name, and the title asks to skip CI
		testEditFileToNewBranch(t, session, "org3", "rw-target", "main", "feature", "README.md", "Hello")
		testPullCreate(t, session, "org3", "rw-target", true, "main", "feature", "Feature [skip ci]")
		pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: target.ID, HeadBranch: "feature"})
		head, err := issues_model.PullHeadCommitID(db.DefaultContext, pr)
		require.NoError(t, err)

		run := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{RepoID: target.ID, RequiredWorkflowID: rw.ID})
		assert.Equal(t, src.ID, run.RequiredWorkflowRepoID)
		assert.Equal(t, pinned, run.GetWorkflowSourceCommit())
		assert.Equal(t, head, run.CommitSHA)
		assert.Equal(t, pr.ID, run.PullRequestID)
		assert.Equal(t, "licence.yml", run.WorkflowID)
		assert.Equal(t, "pull_request", run.TriggerEvent)
		job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{RunID: run.ID})
		assert.Contains(t, string(job.WorkflowPayload), "echo v1")

		vetoedFor := func(doer *user_model.User, pr *issues_model.PullRequest) bool {
			t.Helper()
			pr = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
			perm, err := access_model.GetUserRepoPermission(db.DefaultContext, target, doer)
			require.NoError(t, err)
			vetoes, err := pull_service.MergeVetoes(db.DefaultContext, doer, &perm, pr, "")
			require.NoError(t, err)
			return slices.ContainsFunc(vetoes, func(v pull_service.Veto) bool { return v.Check == pull_service.VetoStatusChecks })
		}
		vetoed := func() bool { t.Helper(); return vetoedFor(user2, pr) }

		t.Run("Organization and instance values and runners only", func(t *testing.T) {
			require.NoError(t, db.Insert(db.DefaultContext, &actions_model.ActionVariable{OwnerID: org3.ID, Name: "ORG_LEVEL", Data: "o"}))
			require.NoError(t, db.Insert(db.DefaultContext, &actions_model.ActionVariable{RepoID: target.ID, Name: "REPO_LEVEL", Data: "r"}))
			vars, err := actions_model.GetVariablesOfRun(db.DefaultContext, run)
			require.NoError(t, err)
			assert.Equal(t, "o", vars["ORG_LEVEL"])
			assert.NotContains(t, vars, "REPO_LEVEL")

			require.Equal(t, actions_model.StatusWaiting, job.Status)
			hasJob := func(runner *actions_model.ActionRunner) bool {
				require.NoError(t, db.Insert(db.DefaultContext, runner))
				jobs, err := actions_model.GetAvailableJobsForRunner(db.DefaultContext, runner)
				require.NoError(t, err)
				return slices.ContainsFunc(jobs, func(j *actions_model.ActionRunJob) bool { return j.ID == job.ID })
			}
			assert.False(t, hasJob(&actions_model.ActionRunner{UUID: "00000000-0000-0000-0000-00000000rw01", TokenHash: "rw01", Name: "repo", RepoID: target.ID}), "a repository runner")
			assert.True(t, hasJob(&actions_model.ActionRunner{UUID: "00000000-0000-0000-0000-00000000rw02", TokenHash: "rw02", Name: "org", OwnerID: org3.ID}))
		})

		t.Run("Blocks merging until it passes", func(t *testing.T) {
			assert.True(t, vetoed(), "waiting")
			assert.True(t, vetoedFor(user1, pr), "a site admin has no exemption")
			pass, err := pull_service.IsPullCommitStatusPass(db.DefaultContext, pr)
			require.NoError(t, err)
			assert.False(t, pass)
			perm, err := access_model.GetUserRepoPermission(db.DefaultContext, target, user2)
			require.NoError(t, err)
			// web, API and AGit merges go through this check (auto merge waits for IsPullCommitStatusPass); skipping the
			// protection check doesn't skip it
			require.Error(t, pull_service.CheckPullMergeable(db.DefaultContext, user2, &perm, pr, pull_service.MergeCheckTypeGeneral, true, repo_model.MergeStyleMerge))

			// a commit status under the check's name is no result of the run
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/rw-target/statuses/"+head, api.CreateStatusOption{
				State: api.CommitStatusSuccess, Context: "Licence / check (required)",
			}).AddTokenAuth(token), http.StatusCreated)
			assert.True(t, vetoed(), "a spoofed status")

			setRequiredRunStatus(t, run, actions_model.StatusFailure)
			assert.True(t, vetoed())
			failed, err := pull_service.IsPullCommitStatusFailed(db.DefaultContext, pr)
			require.NoError(t, err)
			assert.True(t, failed)

			setRequiredRunStatus(t, run, actions_model.StatusSuccess)
			assert.False(t, vetoed())
			pass, err = pull_service.IsPullCommitStatusPass(db.DefaultContext, pr)
			require.NoError(t, err)
			assert.True(t, pass)
		})

		t.Run("Merge box", func(t *testing.T) {
			page := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/org3/rw-target/pulls/%d", pr.Index)), http.StatusOK).Body)
			assert.Contains(t, page.Find("#required-workflow-checks").Text(), "Licence / * (required)")
			assert.Equal(t, 1, page.Find("#required-workflow-checks .commit-status-item").Length())
			// the spoofed status is listed with the commit statuses, not as the required check
			assert.Equal(t, 0, page.Find(".commit-status-list .commit-status-item:contains('Licence / check (required)') .ui.label").Length())
		})

		t.Run("Source moved out or trashed", func(t *testing.T) {
			for _, change := range []string{"owner_id = 2", "trashed_unix = 1"} {
				_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE repository SET "+change+" WHERE id = ?", src.ID)
				require.NoError(t, err)
				checks, state := requiredChecks(t, pr.ID)
				assert.Equal(t, api.CommitStatusFailure, state, change)
				assert.Equal(t, actions_service.RequiredReasonSourceMissing, checks[0].Reason, change)
				assert.True(t, vetoed(), change)
				_, err = db.GetEngine(db.DefaultContext).Exec("UPDATE repository SET owner_id = ?, trashed_unix = 0 WHERE id = ?", org3.ID, src.ID)
				require.NoError(t, err)
			}
			assert.False(t, vetoed())
		})

		t.Run("Actions off in the target", func(t *testing.T) {
			forgery.DisableRepoUnits(t, target, unit_model.TypeActions)
			checks, _ := requiredChecks(t, pr.ID)
			assert.Equal(t, actions_service.RequiredReasonActionsDisabled, checks[0].Reason)
			assert.True(t, vetoed())
			forgery.EnableRepoUnit(t, target, unit_model.TypeActions, nil)
			assert.False(t, vetoed())
		})

		t.Run("Renames that leave it are refused", func(t *testing.T) {
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/repos/org3/rw-target/branches/main", api.UpdateBranchRepoOption{Name: "trunk"}).AddTokenAuth(token4), http.StatusForbidden)
			// an organization owner may, and back
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/repos/org3/rw-target/branches/main", api.UpdateBranchRepoOption{Name: "trunk"}).AddTokenAuth(token), http.StatusNoContent)
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/repos/org3/rw-target/branches/trunk", api.UpdateBranchRepoOption{Name: "main"}).AddTokenAuth(token), http.StatusNoContent)
		})

		t.Run("Rerun though the target disabled a workflow of that name", func(t *testing.T) {
			session4.MakeRequest(t, NewRequest(t, "POST", "/org3/rw-target/actions/disable?workflow=licence.yml"), http.StatusOK)
			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE action_run_job SET status = ? WHERE run_id = ?", actions_model.StatusSuccess, run.ID)
			require.NoError(t, err)
			run := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: run.ID})
			_, err = actions_service.RerunAllJobs(db.DefaultContext, user2, run)
			require.NoError(t, err)
			setRequiredRunStatus(t, run, actions_model.StatusSuccess)
		})

		t.Run("A new head needs a new run", func(t *testing.T) {
			testEditFile(t, session, "org3", "rw-target", "feature", "README.md", "Hello again")
			head2, err := issues_model.PullHeadCommitID(db.DefaultContext, pr)
			require.NoError(t, err)
			require.NotEqual(t, head, head2)
			assert.True(t, vetoed(), "the run of the old head doesn't count")
			run2 := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: target.ID, RequiredWorkflowID: rw.ID, CommitSHA: head2})
			assert.Equal(t, pinned, run2.GetWorkflowSourceCommit(), "still the pinned commit")

			// another pull request with the same head has a run of its own
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/rw-target/branches", api.CreateBranchRepoOption{BranchName: "twin", OldRefName: "feature"}).AddTokenAuth(token), http.StatusCreated)
			testPullCreate(t, session, "org3", "rw-target", true, "main", "twin", "Twin")
			twin := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: target.ID, HeadBranch: "twin"})
			twinRun := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: target.ID, RequiredWorkflowID: rw.ID, PullRequestID: twin.ID})
			assert.Equal(t, head2, twinRun.CommitSHA)
			setRequiredRunStatus(t, run2, actions_model.StatusSuccess)
			assert.False(t, vetoed())
			assert.True(t, vetoedFor(user2, twin), "the other pull request's run doesn't count")
		})

		t.Run("Fork pull requests", func(t *testing.T) {
			session5 := loginUser(t, "user5")
			testRepoFork(t, session5, "org3", "rw-target", "user5", "rw-target")
			testEditFileToNewBranch(t, session5, "user5", "rw-target", "main", "fork-feature", "README.md", "From a fork")
			testPullCreate(t, session5, "user5", "rw-target", false, "main", "fork-feature", "From a fork")
			fork := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: target.ID, HeadBranch: "fork-feature"})
			forkRun := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: target.ID, RequiredWorkflowID: rw.ID, PullRequestID: fork.ID})
			assert.True(t, forkRun.IsForkPullRequest)
			assert.True(t, forkRun.NeedApproval, "as for the repository's own workflows")
			assert.True(t, vetoedFor(user2, fork))
		})

		t.Run("Only the selected repositories", func(t *testing.T) {
			testEditFileToNewBranch(t, session, "org3", "rw-other", "main", "feature", "README.md", "Hello")
			testPullCreate(t, session, "org3", "rw-other", true, "main", "feature", "Feature")
			unittest.AssertNotExistsBean(t, &actions_model.ActionRun{RepoID: other.ID})
		})
		otherPR := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: other.ID, HeadBranch: "feature"})

		t.Run("Branch and tag pins", func(t *testing.T) {
			// a branch pin needs a rule that restricts pushes (here to user2); the short name is stored qualified
			rule := &git_model.ProtectedBranch{RepoID: src.ID, RuleName: "main", CanPush: true, EnableWhitelist: true}
			require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, src, rule, git_model.WhitelistOptions{UserIDs: []int64{user2.ID}}))
			byBranch := valid
			byBranch.Name, byBranch.Ref, byBranch.Target, byBranch.TargetPattern = "Latest", "main", "pattern", "RW-OTH*"
			latest := create(byBranch, http.StatusCreated)
			assert.Equal(t, "refs/heads/main", latest.Ref)
			byTag := byBranch
			byTag.Name, byTag.Ref = "Tagged", "v1"
			tagged := create(byTag, http.StatusCreated)
			assert.Equal(t, "refs/tags/v1", tagged.Ref)
			byTag.Name, byTag.Ref = "Dual tag", "refs/tags/dual"
			create(byTag, http.StatusCreated)

			testEditFile(t, session, "org3", "rw-other", "feature", "README.md", "Hello again")
			latestRun := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: other.ID, RequiredWorkflowID: latest.ID})
			assert.NotEqual(t, pinned, latestRun.GetWorkflowSourceCommit())
			job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{RunID: latestRun.ID})
			assert.Contains(t, string(job.WorkflowPayload), "echo v2")
			taggedRun := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: other.ID, RequiredWorkflowID: tagged.ID})
			assert.Equal(t, pinned, taggedRun.GetWorkflowSourceCommit())
			job = unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{RunID: taggedRun.ID})
			assert.Contains(t, string(job.WorkflowPayload), "echo v1")

			// a repository rename that leaves the pattern is refused for a repository admin
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/repos/org3/rw-other", api.EditRepoOption{Name: new("elsewhere")}).AddTokenAuth(token4), http.StatusForbidden)

			// a new file on the branch needs a new run
			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE action_run SET status = ? WHERE repo_id = ? AND required_workflow_id <> 0", actions_model.StatusSuccess, other.ID)
			require.NoError(t, err)
			_, state := requiredChecks(t, otherPR.ID)
			assert.Equal(t, api.CommitStatusSuccess, state)
			writeRequiredWorkflowSource(t, src, user2, "update", "v3")
			checks, state := requiredChecks(t, otherPR.ID)
			assert.Equal(t, api.CommitStatusPending, state)
			assert.Empty(t, checks[0].Reason)

			// a branch that no longer restricts pushes runs nothing and blocks
			require.NoError(t, git_model.DeleteProtectedBranch(db.DefaultContext, src, rule.ID, true))
			checks, state = requiredChecks(t, otherPR.ID)
			assert.Equal(t, api.CommitStatusFailure, state)
			assert.Equal(t, actions_service.RequiredReasonSourceUnprotected, checks[0].Reason)
			assert.Empty(t, checks[1].Reason, "the tag pin")

			// a pull request moved to a base branch they apply to gets its runs then
			for branch, from := range map[string]string{"next": "main", "feature2": "feature"} {
				MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/rw-other/branches", api.CreateBranchRepoOption{BranchName: branch, OldRefName: from}).AddTokenAuth(token), http.StatusCreated)
			}
			moved := &api.PullRequest{}
			DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/rw-other/pulls", api.CreatePullRequestOption{Head: "feature2", Base: "next", Title: "Moved"}).AddTokenAuth(token), http.StatusCreated), moved)
			unittest.AssertNotExistsBean(t, &actions_model.ActionRun{RepoID: other.ID, PullRequestID: moved.ID})
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", fmt.Sprintf("/api/v1/repos/org3/rw-other/pulls/%d", moved.Index), api.EditPullRequestOption{Base: "main"}).AddTokenAuth(token), http.StatusCreated)
			waitForRequiredRun(t, &actions_model.ActionRun{RepoID: other.ID, RequiredWorkflowID: tagged.ID, PullRequestID: moved.ID})
		})

		t.Run("Delete", func(t *testing.T) {
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("%s/%d", link, rw.ID)).AddTokenAuth(token), http.StatusNoContent)
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("%s/%d", link, rw.ID)).AddTokenAuth(token), http.StatusNotFound)
			assert.False(t, vetoed(), "no longer required")
		})

		t.Run("Settings page", func(t *testing.T) {
			page := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/actions/required_workflows"), http.StatusOK).Body)
			assert.Contains(t, page.Find("#required-workflows").Text(), "Latest")
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/actions/required_workflows", map[string]string{
				"name": "From the page", "repository": "ci-policies", "path": ".forgejo/workflows/licence.yml", "ref": "v1",
				"target": "all", "branch_patterns": "main, release/*",
			}), http.StatusSeeOther)
			created := unittest.AssertExistsAndLoadBean(t, &actions_model.RequiredWorkflow{OwnerID: org3.ID, Name: "From the page"})
			assert.Equal(t, []string{"main", "release/*"}, created.BranchPatterns)
			session.MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("/org/org3/settings/actions/required_workflows/%d/delete", created.ID)), http.StatusOK)
			unittest.AssertNotExistsBean(t, &actions_model.RequiredWorkflow{ID: created.ID})

			loginUser(t, "user4").MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/actions/required_workflows"), http.StatusNotFound)
		})
	})
}
