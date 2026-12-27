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
	"forgejo.org/services/forms"
	notify_service "forgejo.org/services/notify"
	pull_service "forgejo.org/services/pull"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/builder"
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
		writeSourceFile(t, src, user2, "create", ".forgejo/workflows/call-runs-on.yml", "on: pull_request\njobs:\n  call:\n    runs-on: docker\n    uses: ./.forgejo/workflows/licence.yml\n")
		writeSourceFile(t, src, user2, "create", ".forgejo/workflows/call-local-action.yml", "on: pull_request\njobs:\n  call:\n    uses: ./.forgejo/workflows/local.yml\n")
		writeSourceFile(t, src, user2, "create", "ci/lib.yml", "on: workflow_call\njobs:\n  lint:\n    runs-on: docker\n    steps:\n      - run: echo lib\n")
		writeSourceFile(t, src, user2, "create", ".forgejo/workflows/caller.yml", "on: pull_request\njobs:\n  call:\n    uses: ./ci/lib.yml\n")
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
				"unprotected tag":        func(o *api.CreateRequiredWorkflowOption) { o.Ref = "v1" },
				"reflog ref":             func(o *api.CreateRequiredWorkflowOption) { o.Ref = "refs/heads/main@{1}" },
				"range ref":              func(o *api.CreateRequiredWorkflowOption) { o.Ref = "refs/tags/v1..dual" },
				"control ref":            func(o *api.CreateRequiredWorkflowOption) { o.Ref = "refs/tags/v\x011" },
				"long pattern":           func(o *api.CreateRequiredWorkflowOption) { o.BranchPatterns = []string{strings.Repeat("a", 256)} },
				"many branch patterns": func(o *api.CreateRequiredWorkflowOption) {
					o.BranchPatterns = slices.Repeat([]string{"main"}, actions_model.MaxRequiredWorkflowBranchPatterns+1)
				},
				"many repositories": func(o *api.CreateRequiredWorkflowOption) {
					o.TargetRepositories = slices.Repeat([]string{"rw-target"}, actions_model.MaxRequiredWorkflowTargetRepos+1)
				},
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

		// the same files at a commit pin, which needs no protection: refused for what they call
		gitSrc, err := gitrepo.OpenRepository(db.DefaultContext, src)
		require.NoError(t, err)
		tip, err := gitSrc.GetBranchCommitID("main")
		gitSrc.Close()
		require.NoError(t, err)
		for _, file := range []string{"call-runs-on.yml", "call-local-action.yml"} {
			bad := valid
			bad.Ref, bad.Path = tip, ".forgejo/workflows/"+file
			create(bad, http.StatusUnprocessableEntity)
		}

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
			// the same on the web, with a message
			session4.MakeRequest(t, NewRequestWithValues(t, "POST", "/org3/rw-target/settings/rename_branch", map[string]string{"from": "main", "to": "trunk"}), http.StatusSeeOther)
			assert.Contains(t, flashError(t, session4, "/org3/rw-target/branches"), "Licence")
			unittest.AssertExistsAndLoadBean(t, &git_model.Branch{RepoID: target.ID, Name: "main", IsDeleted: false})
			unittest.AssertNotExistsBean(t, &git_model.Branch{RepoID: target.ID, Name: "trunk"})
			// a site admin may, and back; the passing run follows the branch's name both ways
			admin := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteRepository)
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/repos/org3/rw-target/branches/main", api.UpdateBranchRepoOption{Name: "trunk"}).AddTokenAuth(admin), http.StatusNoContent)
			unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: run.ID, RequiredWorkflowBaseBranch: "trunk"})
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/repos/org3/rw-target/branches/trunk", api.UpdateBranchRepoOption{Name: "main"}).AddTokenAuth(admin), http.StatusNoContent)
			assert.False(t, vetoed())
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

		t.Run("Stack panel", func(t *testing.T) {
			twin := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: target.ID, HeadBranch: "twin"})
			stack := &pull_service.Stack{BaseBranch: "main"}
			for _, p := range []*issues_model.PullRequest{unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID}), twin} {
				require.NoError(t, p.LoadIssue(db.DefaultContext))
				stack.Entries = append(stack.Entries, &pull_service.StackEntry{PR: p})
			}
			gitRepo, err := gitrepo.OpenRepository(db.DefaultContext, target)
			require.NoError(t, err)
			defer gitRepo.Close()
			statuses, err := pull_service.StackStatuses(db.DefaultContext, target, gitRepo, stack)
			require.NoError(t, err)
			assert.Equal(t, api.CommitStatusSuccess, statuses[pr.ID].RequiredCheck)
			assert.Equal(t, api.CommitStatusPending, statuses[twin.ID].RequiredCheck, "its required run hasn't passed")

			// a pull request stacked on another is judged as if on the stack base, where it has no run yet
			stack.BaseBranch = "other-base"
			statuses, err = pull_service.StackStatuses(db.DefaultContext, target, gitRepo, stack)
			require.NoError(t, err)
			assert.Empty(t, statuses[pr.ID].RequiredCheck, "no required workflow for that base")
		})

		t.Run("A head that already ran for another pull request", func(t *testing.T) {
			// "late" is opened at X; "early" reaches X afterwards by a fast-forward merge into its head branch
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/rw-target/branches", api.CreateBranchRepoOption{BranchName: "early", OldRefName: "main"}).AddTokenAuth(token), http.StatusCreated)
			testEditFile(t, session, "org3", "rw-target", "early", "README.md", "Early")
			testPullCreate(t, session, "org3", "rw-target", true, "main", "early", "Early")
			early := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: target.ID, HeadBranch: "early"})
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/rw-target/branches", api.CreateBranchRepoOption{BranchName: "late", OldRefName: "early"}).AddTokenAuth(token), http.StatusCreated)
			testEditFile(t, session, "org3", "rw-target", "late", "README.md", "Late")
			testPullCreate(t, session, "org3", "rw-target", true, "main", "late", "Late")
			late := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: target.ID, HeadBranch: "late"})
			x, err := issues_model.PullHeadCommitID(db.DefaultContext, late)
			require.NoError(t, err)
			waitForRequiredRun(t, &actions_model.ActionRun{RepoID: target.ID, RequiredWorkflowID: rw.ID, PullRequestID: late.ID, CommitSHA: x})

			into := &api.PullRequest{}
			DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/rw-target/pulls", api.CreatePullRequestOption{Head: "late", Base: "early", Title: "Late into early"}).AddTokenAuth(token), http.StatusCreated), into)
			MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/org3/rw-target/pulls/%d/merge", into.Index), &forms.MergePullRequestForm{Do: string(repo_model.MergeStyleFastForwardOnly)}).AddTokenAuth(token), http.StatusOK)
			earlyRun := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: target.ID, RequiredWorkflowID: rw.ID, PullRequestID: early.ID, CommitSHA: x})
			assert.Equal(t, "main", earlyRun.RequiredWorkflowBaseBranch)
		})

		t.Run("Triggered by the Actions user", func(t *testing.T) {
			cond := builder.Eq{"pull_request_id": pr.ID, "required_workflow_id": rw.ID}
			before, err := db.GetEngine(db.DefaultContext).Where(cond).Count(new(actions_model.ActionRun))
			require.NoError(t, err)
			pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
			require.NoError(t, pr.LoadIssue(db.DefaultContext))
			notify_service.PullRequestSynchronized(db.DefaultContext, user_model.NewActionsUser(), pr)
			after, err := db.GetEngine(db.DefaultContext).Where(cond).Count(new(actions_model.ActionRun))
			require.NoError(t, err)
			assert.Equal(t, before+1, after, "a pull request the Actions user pushed to still gets its required run")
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
			// a branch pin needs rules that restrict pushes (here to user2) and merges, and that don't leave the file
			// unprotected; the short name is stored qualified
			rule := &git_model.ProtectedBranch{RepoID: src.ID, RuleName: "main", CanPush: true, EnableWhitelist: true}
			saveRule := func() {
				t.Helper()
				require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, src, rule, git_model.WhitelistOptions{UserIDs: []int64{user2.ID}, MergeUserIDs: []int64{user2.ID}}))
			}
			byBranch := valid
			byBranch.Name, byBranch.Ref, byBranch.Target, byBranch.TargetPattern = "Latest", "main", "pattern", "RW-OTH*"
			saveRule()
			create(byBranch, http.StatusUnprocessableEntity) // any writer may merge into it
			rule.RequiredApprovals = 1
			saveRule()
			create(byBranch, http.StatusUnprocessableEntity) // an approval given before a later push still counts
			rule.DismissStaleApprovals = true
			saveRule()
			byApprovals := byBranch
			byApprovals.Name = "Approvals"
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("%s/%d", link, create(byApprovals, http.StatusCreated).ID)).AddTokenAuth(token), http.StatusNoContent)
			rule.RequiredApprovals, rule.DismissStaleApprovals = 0, false
			rule.EnableMergeWhitelist, rule.UnprotectedFilePatterns = true, ".forgejo/**"
			saveRule()
			create(byBranch, http.StatusUnprocessableEntity) // any writer may push the file
			rule.UnprotectedFilePatterns = "docs/**"
			saveRule()
			latest := create(byBranch, http.StatusCreated)
			assert.Equal(t, "refs/heads/main", latest.Ref)
			// a tag pin needs a tag protection rule
			byTag := byBranch
			byTag.Name, byTag.Ref = "Tagged", "v1"
			create(byTag, http.StatusUnprocessableEntity)
			tagRule := &git_model.ProtectedTag{RepoID: src.ID, NamePattern: "v*"}
			require.NoError(t, git_model.InsertProtectedTag(db.DefaultContext, tagRule))
			require.NoError(t, git_model.InsertProtectedTag(db.DefaultContext, &git_model.ProtectedTag{RepoID: src.ID, NamePattern: "dual"}))
			tagged := create(byTag, http.StatusCreated)
			assert.Equal(t, "refs/tags/v1", tagged.Ref)
			byTag.Name, byTag.Ref = "Dual tag", "refs/tags/dual"
			create(byTag, http.StatusCreated)

			// every file the workflow calls must be protected like the workflow file itself
			calls := byBranch
			calls.Name, calls.Path = "Calls", ".forgejo/workflows/caller.yml"
			rule.UnprotectedFilePatterns = "ci/**"
			saveRule()
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", link, calls).AddTokenAuth(token), http.StatusUnprocessableEntity)
			assert.Contains(t, resp.Body.String(), "a branch pin needs")
			rule.UnprotectedFilePatterns = "docs/**"
			saveRule()
			callsRW := create(calls, http.StatusCreated)

			// a pull mirror's branches and tags follow its remote, whatever the rules say: only a commit pin
			setMirror := func(mirror bool) {
				t.Helper()
				_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE repository SET is_mirror = ? WHERE id = ?", mirror, src.ID)
				require.NoError(t, err)
			}
			setMirror(true)
			ofMirror := byBranch
			ofMirror.Name = "Mirror"
			create(ofMirror, http.StatusUnprocessableEntity)
			ofMirror.Ref = "v1"
			create(ofMirror, http.StatusUnprocessableEntity)
			ofMirror.Ref = pinned
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("%s/%d", link, create(ofMirror, http.StatusCreated).ID)).AddTokenAuth(token), http.StatusNoContent)
			checks, _ := requiredChecks(t, otherPR.ID)
			assert.Equal(t, actions_service.RequiredReasonSourceUnprotected, checks[0].Reason, "a branch pin of a source that became a mirror")
			setMirror(false)

			testEditFile(t, session, "org3", "rw-other", "feature", "README.md", "Hello again")
			var state api.CommitStatusState
			latestRun := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: other.ID, RequiredWorkflowID: latest.ID})
			assert.NotEqual(t, pinned, latestRun.GetWorkflowSourceCommit())
			job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{RunID: latestRun.ID})
			assert.Contains(t, string(job.WorkflowPayload), "echo v2")
			taggedRun := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: other.ID, RequiredWorkflowID: tagged.ID})
			assert.Equal(t, pinned, taggedRun.GetWorkflowSourceCommit())
			job = unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{RunID: taggedRun.ID})
			assert.Contains(t, string(job.WorkflowPayload), "echo v1")
			callsRun := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: other.ID, RequiredWorkflowID: callsRW.ID})
			var callsJobs []*actions_model.ActionRunJob
			require.NoError(t, db.GetEngine(db.DefaultContext).Where(builder.Eq{"run_id": callsRun.ID}).Find(&callsJobs))
			assert.True(t, slices.ContainsFunc(callsJobs, func(j *actions_model.ActionRunJob) bool {
				return strings.Contains(string(j.WorkflowPayload), "echo lib")
			}), "the called workflow, read from the source")

			// a repository rename that leaves the pattern is refused for a repository admin
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/repos/org3/rw-other", api.EditRepoOption{Name: new("elsewhere")}).AddTokenAuth(token4), http.StatusForbidden)
			resp = session4.MakeRequest(t, NewRequestWithValues(t, "POST", "/org3/rw-other/settings", map[string]string{"action": "update", "repo_name": "elsewhere"}), http.StatusOK)
			assert.Contains(t, resp.Body.String(), "would stop the required workflow")
			unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: other.ID, LowerName: "rw-other"})

			// a new file on the branch needs a new run
			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE action_run SET status = ? WHERE repo_id = ? AND required_workflow_id <> 0", actions_model.StatusSuccess, other.ID)
			require.NoError(t, err)
			_, state = requiredChecks(t, otherPR.ID)
			assert.Equal(t, api.CommitStatusSuccess, state)
			writeRequiredWorkflowSource(t, src, user2, "update", "v3")
			checks, state = requiredChecks(t, otherPR.ID)
			assert.Equal(t, api.CommitStatusPending, state)
			assert.Empty(t, checks[0].Reason)

			// a rule that leaves only a called file unprotected: no run for that workflow, and the merge box says why
			rule.UnprotectedFilePatterns = "ci/**"
			saveRule()
			checks, state = requiredChecks(t, otherPR.ID)
			assert.Equal(t, api.CommitStatusFailure, state)
			assert.Empty(t, checks[0].Reason, "the workflow that calls nothing")
			callsCheck := checks[slices.IndexFunc(checks, func(c *pull_service.RequiredWorkflowCheck) bool { return c.Context == callsRW.CheckContext })]
			assert.Equal(t, actions_service.RequiredReasonSourceUnprotected, callsCheck.Reason)
			runsOf := func(rwID int64) int64 {
				t.Helper()
				n, err := db.GetEngine(db.DefaultContext).Where(builder.Eq{"pull_request_id": otherPR.ID, "required_workflow_id": rwID}).Count(new(actions_model.ActionRun))
				require.NoError(t, err)
				return n
			}
			latestRuns, callsRuns := runsOf(latest.ID), runsOf(callsRW.ID)
			synced := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: otherPR.ID})
			require.NoError(t, synced.LoadIssue(db.DefaultContext))
			notify_service.PullRequestSynchronized(db.DefaultContext, user2, synced)
			assert.Equal(t, latestRuns+1, runsOf(latest.ID))
			assert.Equal(t, callsRuns, runsOf(callsRW.ID), "no run while a called file is unprotected")
			page := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/org3/rw-other/pulls/%d", otherPR.Index)), http.StatusOK).Body)
			assert.Equal(t, 1, strings.Count(page.Find("#required-workflow-checks").Text(), "is no longer protected"))

			// a branch that leaves the file unprotected, lets any writer merge or no longer restricts pushes runs
			// nothing and blocks
			unprotected := func(msg string) {
				t.Helper()
				checks, state = requiredChecks(t, otherPR.ID)
				assert.Equal(t, api.CommitStatusFailure, state, msg)
				assert.Equal(t, actions_service.RequiredReasonSourceUnprotected, checks[0].Reason, msg)
				assert.Empty(t, checks[1].Reason, "the tag pin")
			}
			rule.UnprotectedFilePatterns = ".forgejo/**"
			saveRule()
			unprotected("the file is unprotected")
			rule.UnprotectedFilePatterns, rule.EnableMergeWhitelist = "", false
			saveRule()
			unprotected("any writer may merge")
			require.NoError(t, git_model.DeleteProtectedBranch(db.DefaultContext, src, rule.ID, true))
			unprotected("no rule")

			// so does a tag that lost its protection
			require.NoError(t, git_model.DeleteProtectedTag(db.DefaultContext, tagRule))
			checks, _ = requiredChecks(t, otherPR.ID)
			assert.Equal(t, actions_service.RequiredReasonSourceUnprotected, checks[1].Reason)
			tagRule.ID = 0
			require.NoError(t, git_model.InsertProtectedTag(db.DefaultContext, tagRule))

			// a pull request moved to a base branch they apply to gets its runs then
			for branch, from := range map[string]string{"next": "main", "feature2": "feature"} {
				MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/rw-other/branches", api.CreateBranchRepoOption{BranchName: branch, OldRefName: from}).AddTokenAuth(token), http.StatusCreated)
			}
			moved := &api.PullRequest{}
			DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/rw-other/pulls", api.CreatePullRequestOption{Head: "feature2", Base: "next", Title: "Moved"}).AddTokenAuth(token), http.StatusCreated), moved)
			unittest.AssertNotExistsBean(t, &actions_model.ActionRun{RepoID: other.ID, PullRequestID: moved.ID})
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", fmt.Sprintf("/api/v1/repos/org3/rw-other/pulls/%d", moved.Index), api.EditPullRequestOption{Base: "main"}).AddTokenAuth(token), http.StatusCreated)
			onMain := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: other.ID, RequiredWorkflowID: tagged.ID, PullRequestID: moved.ID})
			assert.Equal(t, "main", onMain.RequiredWorkflowBaseBranch)

			// a run counts for the base branch it was made for only
			both := valid
			both.Name, both.Target, both.TargetRepositories, both.BranchPatterns = "Both", "selected", []string{"rw-other"}, []string{"main", "next"}
			bothRW := create(both, http.StatusCreated)
			retarget := func(base string) {
				t.Helper()
				MakeRequest(t, NewRequestWithJSON(t, "PATCH", fmt.Sprintf("/api/v1/repos/org3/rw-other/pulls/%d", moved.Index), api.EditPullRequestOption{Base: base}).AddTokenAuth(token), http.StatusCreated)
			}
			bothState := func() api.CommitStatusState {
				t.Helper()
				checks, _ := requiredChecks(t, moved.ID)
				i := slices.IndexFunc(checks, func(c *pull_service.RequiredWorkflowCheck) bool { return c.Context == bothRW.CheckContext })
				require.GreaterOrEqual(t, i, 0)
				return checks[i].State
			}
			retarget("next")
			onNext := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: other.ID, RequiredWorkflowID: bothRW.ID, PullRequestID: moved.ID, RequiredWorkflowBaseBranch: "next"})
			setRequiredRunStatus(t, onNext, actions_model.StatusSuccess)
			assert.Equal(t, api.CommitStatusSuccess, bothState())
			retarget("main")
			failing := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: other.ID, RequiredWorkflowID: bothRW.ID, PullRequestID: moved.ID, RequiredWorkflowBaseBranch: "main"})
			setRequiredRunStatus(t, failing, actions_model.StatusFailure)
			assert.Equal(t, api.CommitStatusFailure, bothState())
			// with the newer run gone, the passing run for the other base doesn't count
			_, err = db.GetEngine(db.DefaultContext).ID(failing.ID).Delete(new(actions_model.ActionRun))
			require.NoError(t, err)
			// and it is not older than the last change of the base branch, so only its base branch rules it out
			_, err = db.GetEngine(db.DefaultContext).Exec("UPDATE action_run SET created = (SELECT MAX(created_unix) FROM comment WHERE issue_id = ? AND type = ?) WHERE id = ?",
				unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: moved.ID}).IssueID, issues_model.CommentTypeChangeTargetBranch, onNext.ID)
			require.NoError(t, err)
			assert.Equal(t, api.CommitStatusPending, bothState(), "the run for next doesn't count on main")

			// nor does it after a move away and back that made no run (Actions was off): it is from before the last change
			_, err = db.GetEngine(db.DefaultContext).Exec("UPDATE action_run SET created = created - 3600 WHERE id = ?", onNext.ID)
			require.NoError(t, err)
			forgery.DisableRepoUnits(t, other, unit_model.TypeActions)
			retarget("next")
			forgery.EnableRepoUnit(t, other, unit_model.TypeActions, nil)
			unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRun{ID: onNext.ID, Status: actions_model.StatusSuccess, RequiredWorkflowBaseBranch: "next"})
			assert.Equal(t, api.CommitStatusPending, bothState(), "no run since the base changed")
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("%s/%d", link, bothRW.ID)).AddTokenAuth(token), http.StatusNoContent)
		})

		t.Run("A stack merges one pull request at a time", func(t *testing.T) {
			stackCommit(t, user2, target, "main", "s1", "create", "s1.txt", "s1")
			s1 := stackPull(t, user2, target, "main", "s1")
			stackCommit(t, user2, target, "s1", "s2", "create", "s2.txt", "s2")
			s2 := stackPull(t, user2, target, "s1", "s2")
			s1Run := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: target.ID, RequiredWorkflowID: rw.ID, PullRequestID: s1.ID})
			setRequiredRunStatus(t, s1Run, actions_model.StatusSuccess)
			unittest.AssertNotExistsBean(t, &actions_model.ActionRun{RepoID: target.ID, PullRequestID: s2.ID}) // its base has no required workflow

			// the panel says why Merge stack is off, and the merge is refused with the same reason
			const reason = "merge the pull requests one at a time"
			doc := stackPage(t, session, target, s2)
			assert.Contains(t, doc.Find("#merge-stack-blocked").Text(), reason)
			var heads []string
			for _, h := range stackHeads(t, target, s1, s2) {
				heads = append(heads, fmt.Sprintf("%d:%s", h.Index, h.HeadCommitID))
			}
			assert.Contains(t, postMergeStack(t, session, target, s2, stackValues(heads, false)), reason)
			assertMerged(t, false, s1, s2)

			// one at a time: the lower one merges, the upper one moves to main, gets its run there and merges
			merge := func(p *issues_model.PullRequest) {
				t.Helper()
				MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/org3/rw-target/pulls/%d/merge", p.Index), &forms.MergePullRequestForm{Do: string(repo_model.MergeStyleMerge)}).AddTokenAuth(token), http.StatusOK)
			}
			merge(s1)
			if unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: s2.ID}).BaseBranch != "main" {
				MakeRequest(t, NewRequestWithJSON(t, "PATCH", fmt.Sprintf("/api/v1/repos/org3/rw-target/pulls/%d", s2.Index), api.EditPullRequestOption{Base: "main"}).AddTokenAuth(token), http.StatusCreated)
			}
			s2Run := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: target.ID, RequiredWorkflowID: rw.ID, PullRequestID: s2.ID, RequiredWorkflowBaseBranch: "main"})
			assert.True(t, vetoedFor(user2, s2), "waiting for its run")
			setRequiredRunStatus(t, s2Run, actions_model.StatusSuccess)
			merge(s2)
			assertMerged(t, true, s1, s2)
		})

		t.Run("Actions hidden for the organization", func(t *testing.T) {
			require.NoError(t, db.Insert(db.DefaultContext, &repo_model.OrgUnit{OrgID: org3.ID, Type: unit_model.TypeActions, Disabled: true}))
			defer func() {
				_, err := db.DeleteByBean(db.DefaultContext, &repo_model.OrgUnit{OrgID: org3.ID, Type: unit_model.TypeActions})
				require.NoError(t, err)
			}()
			// it keeps blocking, with a reason
			checks, state := requiredChecks(t, pr.ID)
			assert.Equal(t, api.CommitStatusFailure, state)
			assert.Equal(t, actions_service.RequiredReasonActionsDisabled, checks[0].Reason)
			assert.True(t, vetoed())
			page := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/org3/rw-target/pulls/%d", pr.Index)), http.StatusOK).Body)
			assert.Contains(t, page.Find("#required-workflow-checks").Text(), "can't merge until Actions is on again or an organization owner removes the required workflow")

			// owners still list and remove them, on the web and the API; they can't add one, and others see nothing
			var list []*api.RequiredWorkflow
			DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", link).AddTokenAuth(token), http.StatusOK), &list)
			assert.NotEmpty(t, list)
			MakeRequest(t, NewRequest(t, "GET", link).AddTokenAuth(token4), http.StatusForbidden)
			extra := valid
			extra.Name = "While hidden"
			create(extra, http.StatusNotFound)
			page = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/actions/required_workflows"), http.StatusOK).Body)
			assert.Contains(t, page.Find("#required-workflows").Text(), "Latest")
			assert.Equal(t, 1, page.Find("#required-workflows-actions-off").Length())
			assert.Equal(t, 0, page.Find("input[name=path]").Length(), "no form to add one")
			assert.Equal(t, 1, page.Find(`a.item[href="/org/org3/settings/actions/required_workflows"]`).Length(), "the menu still links to the page")
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/actions/required_workflows", map[string]string{
				"name": "While hidden", "repository": "ci-policies", "path": ".forgejo/workflows/licence.yml", "ref": pinned, "target": "all",
			}), http.StatusNotFound)
			loginUser(t, "user4").MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/actions/required_workflows"), http.StatusNotFound)
			for _, name := range []string{"Latest", "Dual tag"} {
				gone := unittest.AssertExistsAndLoadBean(t, &actions_model.RequiredWorkflow{OwnerID: org3.ID, Name: name})
				if name == "Latest" {
					session.MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("/org/org3/settings/actions/required_workflows/%d/delete", gone.ID)), http.StatusOK)
				} else {
					MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("%s/%d", link, gone.ID)).AddTokenAuth(token), http.StatusNoContent)
				}
				unittest.AssertNotExistsBean(t, &actions_model.RequiredWorkflow{ID: gone.ID})
			}
		})

		t.Run("Delete", func(t *testing.T) {
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("%s/%d", link, rw.ID)).AddTokenAuth(token), http.StatusNoContent)
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("%s/%d", link, rw.ID)).AddTokenAuth(token), http.StatusNotFound)
			assert.False(t, vetoed(), "no longer required")
		})

		t.Run("Settings page", func(t *testing.T) {
			page := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/actions/required_workflows"), http.StatusOK).Body)
			assert.Contains(t, page.Find("#required-workflows").Text(), "Tagged")
			assert.Equal(t, 0, page.Find("#required-workflows-actions-off").Length())
			// values longer than the columns are refused with a message, not stored
			for field, value := range map[string]string{
				"path": strings.Repeat("a", 300) + ".yml", "ref": "refs/tags/" + strings.Repeat("a", 300), "target_pattern": strings.Repeat("a", 300),
				"branch_patterns": strings.Repeat("a", 300), "target_repositories": strings.Repeat("rw-target,", actions_model.MaxRequiredWorkflowTargetRepos+1),
			} {
				form := map[string]string{"name": "Too long", "repository": "ci-policies", "path": ".forgejo/workflows/licence.yml", "ref": "v1", "target": "all"}
				form[field] = value
				switch field {
				case "target_pattern":
					form["target"] = "pattern"
				case "target_repositories":
					form["target"] = "selected"
				}
				session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/actions/required_workflows", form), http.StatusSeeOther)
				assert.NotEmpty(t, flashError(t, session, "/org/org3/settings/actions/required_workflows"), field)
				unittest.AssertNotExistsBean(t, &actions_model.RequiredWorkflow{OwnerID: org3.ID, Name: "Too long"})
			}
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
