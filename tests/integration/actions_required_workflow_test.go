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
	pull_service "forgejo.org/services/pull"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func requiredWorkflowFile(marker string) string {
	return fmt.Sprintf(`name: licence
on: push
jobs:
  check:
    runs-on: docker
    steps:
      - run: echo %s
`, marker)
}

// writeRequiredWorkflowSource writes the workflow file to main of repo and returns the commit.
func writeRequiredWorkflowSource(t *testing.T, repo *repo_model.Repository, doer *user_model.User, op, marker string) string {
	t.Helper()
	file := &files_service.ChangeRepoFile{
		Operation: op, TreePath: ".forgejo/workflows/licence.yml", ContentReader: strings.NewReader(requiredWorkflowFile(marker)),
	}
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
		Message: "licence " + marker,
	})
	require.NoError(t, err)
	return resp.Commit.SHA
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

func TestActionsRequiredWorkflow(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2}) // owner of org3
		user4 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4}) // member of org3, not an owner
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		session := loginUser(t, "user2")
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository)

		// the source is private and holds no workflow for its own pull requests to run
		src := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{Name: "ci-policies", Files: forgery.FilesInit{}, IsPrivate: true})
		pinned := writeRequiredWorkflowSource(t, src, user2, "create", "v1")

		// targets without workflows of their own; user4 administers the target
		target := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{Name: "rw-target", Files: forgery.FilesInit{}})
		forgery.EnableRepoUnit(t, target, unit_model.TypeActions, nil)
		require.NoError(t, repo_module.AddCollaborator(db.DefaultContext, target, user4, perm.AccessModeAdmin))
		other := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{Name: "rw-other", Files: forgery.FilesInit{}})
		forgery.EnableRepoUnit(t, other, unit_model.TypeActions, nil)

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
			bad := valid
			bad.Ref = "no-such-branch"
			create(bad, http.StatusUnprocessableEntity)
			bad = valid
			bad.Path = ".forgejo/workflows/missing.yml"
			create(bad, http.StatusUnprocessableEntity)
			bad = valid
			bad.TargetRepositories = []string{"no-such-repo"}
			create(bad, http.StatusUnprocessableEntity)
			bad = valid
			bad.Repository = "repo1" // not a repository of org3
			create(bad, http.StatusUnprocessableEntity)
			bad = valid
			bad.Name = "Lic*"
			create(bad, http.StatusUnprocessableEntity)
			bad = valid
			bad.Target = "some"
			create(bad, http.StatusUnprocessableEntity)
		})

		rw := create(valid, http.StatusCreated)
		assert.Equal(t, "Licence / * (required)", rw.CheckContext)
		assert.Equal(t, []string{"rw-target"}, rw.TargetRepositories)
		assert.Equal(t, "ci-policies", rw.Repository)
		create(valid, http.StatusConflict)

		var list []*api.RequiredWorkflow
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", link).AddTokenAuth(token), http.StatusOK), &list)
		require.Len(t, list, 1)
		assert.Equal(t, rw.ID, list[0].ID)

		t.Run("Repository admins can't remove it", func(t *testing.T) {
			session4 := loginUser(t, "user4")
			token4 := getTokenForLoggedInUser(t, session4, auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository)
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
		assert.Equal(t, "licence.yml", run.WorkflowID)
		assert.Equal(t, "pull_request", run.TriggerEvent)
		job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{RunID: run.ID})
		assert.Contains(t, string(job.WorkflowPayload), "echo v1")

		vetoed := func() bool {
			t.Helper()
			perm, err := access_model.GetUserRepoPermission(db.DefaultContext, target, user2)
			require.NoError(t, err)
			vetoes, err := pull_service.MergeVetoes(db.DefaultContext, user2, &perm, pr, "")
			require.NoError(t, err)
			return slices.ContainsFunc(vetoes, func(v pull_service.Veto) bool { return v.Check == pull_service.VetoStatusChecks })
		}
		setRunStatus := func(status actions_model.Status) {
			t.Helper()
			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE action_run SET status = ? WHERE id = ?", status, run.ID)
			require.NoError(t, err)
		}

		t.Run("Blocks merging until it passes", func(t *testing.T) {
			assert.True(t, vetoed(), "waiting")
			pass, err := pull_service.IsPullCommitStatusPass(db.DefaultContext, pr)
			require.NoError(t, err)
			assert.False(t, pass)

			// a commit status under the check's name is no result of the run
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/rw-target/statuses/"+head, api.CreateStatusOption{
				State: api.CommitStatusSuccess, Context: "Licence / check (required)",
			}).AddTokenAuth(token), http.StatusCreated)
			assert.True(t, vetoed(), "a spoofed status")

			setRunStatus(actions_model.StatusFailure)
			assert.True(t, vetoed())
			failed, err := pull_service.IsPullCommitStatusFailed(db.DefaultContext, pr)
			require.NoError(t, err)
			assert.True(t, failed)

			setRunStatus(actions_model.StatusSuccess)
			assert.False(t, vetoed())
			pass, err = pull_service.IsPullCommitStatusPass(db.DefaultContext, pr)
			require.NoError(t, err)
			assert.True(t, pass)
		})

		t.Run("A new head needs a new run", func(t *testing.T) {
			testEditFile(t, session, "org3", "rw-target", "feature", "README.md", "Hello again")
			head2, err := issues_model.PullHeadCommitID(db.DefaultContext, pr)
			require.NoError(t, err)
			require.NotEqual(t, head, head2)
			run2 := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: target.ID, RequiredWorkflowID: rw.ID, CommitSHA: head2})
			assert.Equal(t, pinned, run2.GetWorkflowSourceCommit(), "still the pinned commit")
		})

		t.Run("Only the selected repositories", func(t *testing.T) {
			testEditFileToNewBranch(t, session, "org3", "rw-other", "main", "feature", "README.md", "Hello")
			testPullCreate(t, session, "org3", "rw-other", true, "main", "feature", "Feature")
			unittest.AssertNotExistsBean(t, &actions_model.ActionRun{RepoID: other.ID})
		})

		t.Run("A branch ref runs the latest file", func(t *testing.T) {
			byBranch := valid
			byBranch.Name, byBranch.Ref, byBranch.Target, byBranch.TargetPattern = "Latest", "main", "pattern", "RW-OTH*"
			rw2 := create(byBranch, http.StatusCreated)
			testEditFile(t, session, "org3", "rw-other", "feature", "README.md", "Hello again")
			run := waitForRequiredRun(t, &actions_model.ActionRun{RepoID: other.ID, RequiredWorkflowID: rw2.ID})
			assert.NotEqual(t, pinned, run.GetWorkflowSourceCommit())
			job := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionRunJob{RunID: run.ID})
			assert.Contains(t, string(job.WorkflowPayload), "echo v2")
		})

		t.Run("Delete", func(t *testing.T) {
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("%s/%d", link, rw.ID)).AddTokenAuth(token), http.StatusNoContent)
			MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("%s/%d", link, rw.ID)).AddTokenAuth(token), http.StatusNotFound)
			setRunStatus(actions_model.StatusFailure)
			assert.False(t, vetoed(), "no longer required")
		})

		t.Run("Settings page", func(t *testing.T) {
			page := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/actions/required_workflows"), http.StatusOK).Body)
			assert.Contains(t, page.Find("#required-workflows").Text(), "Latest")
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/org/org3/settings/actions/required_workflows", map[string]string{
				"name": "From the page", "repository": "ci-policies", "path": ".forgejo/workflows/licence.yml", "ref": "main",
				"target": "all", "branch_patterns": "main, release/*",
			}), http.StatusSeeOther)
			created := unittest.AssertExistsAndLoadBean(t, &actions_model.RequiredWorkflow{OwnerID: org3.ID, Name: "From the page"})
			assert.Equal(t, []string{"main", "release/*"}, created.BranchPatterns)
			session.MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("/org/org3/settings/actions/required_workflows/%d/delete", created.ID)), http.StatusSeeOther)
			unittest.AssertNotExistsBean(t, &actions_model.RequiredWorkflow{ID: created.ID})

			loginUser(t, "user4").MakeRequest(t, NewRequest(t, "GET", "/org/org3/settings/actions/required_workflows"), http.StatusNotFound)
		})
	})
}
