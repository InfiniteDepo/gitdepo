// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"testing"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/queue"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What a repository adds to an organization environment it inherits only makes it stricter for the repository's jobs:
// a narrower ref, one more approval (from its own list), more runner labels, its own secrets under the organization's.
func TestEnvironmentAdditionGate(t *testing.T) {
	defer unittest.OverrideFixtures("services/actions/TestGetSecretsOfJob")()
	require.NoError(t, unittest.PrepareTestDatabase())
	cfg, err := setting.NewConfigProviderFromData("[queue.actions_ready_job]\nTYPE = channel\n")
	require.NoError(t, err)
	defer test.MockVariableValue(&setting.CfgProvider, cfg)()
	q := queue.CreateUniqueQueue(t.Context(), "actions_ready_job", func(items ...*jobUpdate) []*jobUpdate { return nil })
	require.NotNil(t, q)
	defer test.MockVariableValue(&jobEmitterQueue, q)()

	ctx := audit_model.WithSystem(t.Context(), "test")
	_, err = db.GetEngine(ctx).Exec("UPDATE repository SET owner_id = 3 WHERE id = 63")
	require.NoError(t, err)
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 63})
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	user4 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	for _, u := range []*user_model.User{user2, user4} {
		require.NoError(t, repo_module.AddCollaborator(ctx, repo, u, perm.AccessModeRead))
	}

	live := &actions_model.ActionEnvironment{
		OwnerID: 3, Name: "live", RepoIDs: []int64{63}, RunnerLabels: []string{"secure"},
		RefPolicy: actions_model.EnvironmentRefPatterns, RefPatterns: []actions_model.EnvironmentRefPattern{{Type: actions_model.EnvironmentPatternBranch, Pattern: "release/*"}},
	}
	require.NoError(t, actions_model.CreateEnvironment(ctx, live, []actions_model.ActionEnvironmentReviewer{{UserID: 2}}))
	addition := func(t *testing.T, userIDs ...int64) {
		t.Helper()
		a := &actions_model.ActionEnvironmentAddition{
			RunnerLabels: []string{"eu"},
			RefPatterns:  []actions_model.EnvironmentRefPattern{{Type: actions_model.EnvironmentPatternBranch, Pattern: "release/2*"}},
		}
		require.NoError(t, SaveEnvironmentAddition(ctx, admin, repo, live, a, userIDs, nil))
	}
	addition(t, 4)
	_, err = secret_model.InsertEncryptedEnvironmentSecret(ctx, 3, 0, live.ID, "LEVEL", "org environment")
	require.NoError(t, err)
	_, err = secret_model.InsertEncryptedEnvironmentSecret(ctx, 0, 63, live.ID, "LEVEL", "repository")
	require.NoError(t, err)
	_, err = secret_model.InsertEncryptedEnvironmentSecret(ctx, 0, 63, live.ID, "STAGING_ONLY", "repository")
	require.NoError(t, err)
	_, err = actions_model.InsertEnvironmentVariable(ctx, 0, 63, live.ID, "COLOR", "blue")
	require.NoError(t, err)

	reset := func(t *testing.T, ref string) *actions_model.ActionRunJob {
		t.Helper()
		_, err := db.GetEngine(ctx).Exec("DELETE FROM action_deployment")
		require.NoError(t, err)
		return gateJob(t, envWorkflow("    environment: live\n"), ref)
	}
	review := func(t *testing.T, job *actions_model.ActionRunJob, doer *user_model.User) error {
		t.Helper()
		run, err := actions_model.GetRunByID(ctx, job.RunID)
		require.NoError(t, err)
		_, err = ReviewDeployments(ctx, doer, run, []int64{job.ID}, true, "")
		return err
	}

	t.Run("a ref the organization allows but the repository doesn't is refused", func(t *testing.T) {
		job := reset(t, "refs/heads/release/1.0")
		b, err := gateEnvironment(ctx, job)
		require.NoError(t, err)
		assert.Equal(t, behaviourFailJob, b)
		assert.Equal(t, actions_model.DeploymentReasonRefNotAllowed, deploymentOf(t, job).Reason)
	})

	t.Run("one approval from each list", func(t *testing.T) {
		since := auditMaxID(t)
		job := reset(t, "refs/heads/release/2.0")
		b, err := gateEnvironment(ctx, job)
		require.NoError(t, err)
		require.Equal(t, behaviourHoldJob, b)
		require.Equal(t, actions_model.DeploymentWaitingReview, deploymentOf(t, job).Status)

		require.NoError(t, review(t, job, user2))
		d := deploymentOf(t, job)
		assert.Equal(t, actions_model.DeploymentWaitingReview, d.Status, "the repository's reviewers have not approved yet")
		assert.EqualValues(t, 2, d.PartialReviewedBy)
		assert.Zero(t, d.ReviewedBy)
		require.ErrorIs(t, review(t, job, user2), ErrReviewForbidden, "the same list again")

		require.NoError(t, review(t, job, user4))
		d = deploymentOf(t, job)
		assert.Equal(t, actions_model.DeploymentWaitingTimer, d.Status)
		assert.EqualValues(t, 4, d.ReviewedBy)
		b, err = gateEnvironment(ctx, job)
		require.NoError(t, err)
		assert.Equal(t, behaviourExecuteJob, b)
		assert.Equal(t, []string{"docker", "secure", "eu"}, job.RunsOn, "the labels of both levels")

		approvals := auditActions(t, since, "repo.actions_deployment.approved")
		require.Len(t, approvals, 2)
		assert.Contains(t, approvals[0].Data, `"partial":true`)
		assert.NotContains(t, approvals[1].Data, `"partial"`)

		got, err := getSecretsOfJob(ctx, job)
		require.NoError(t, err)
		assert.Equal(t, "org environment", got["LEVEL"], "the organization's value wins")
		assert.Equal(t, "repository", got["STAGING_ONLY"])
		vars, err := getVariablesOfJob(ctx, job)
		require.NoError(t, err)
		assert.Equal(t, "blue", vars["COLOR"])
	})

	t.Run("a reviewer on both lists approves both", func(t *testing.T) {
		addition(t, 2)
		job := reset(t, "refs/heads/release/2.0")
		_, err := gateEnvironment(ctx, job)
		require.NoError(t, err)
		require.NoError(t, review(t, job, user2))
		assert.Equal(t, actions_model.DeploymentWaitingTimer, deploymentOf(t, job).Status)
	})

	t.Run("an approval is revoked when the repository adds reviewers before the release", func(t *testing.T) {
		addition(t)
		job := reset(t, "refs/heads/release/2.0")
		_, err := gateEnvironment(ctx, job)
		require.NoError(t, err)
		require.NoError(t, review(t, job, user2))
		require.Equal(t, actions_model.DeploymentWaitingTimer, deploymentOf(t, job).Status)
		addition(t, 4)
		b, err := gateEnvironment(ctx, job)
		require.NoError(t, err)
		assert.Equal(t, behaviourHoldJob, b)
		d := deploymentOf(t, job)
		assert.Equal(t, actions_model.DeploymentWaitingReview, d.Status)
		assert.Zero(t, d.ReviewedBy)
	})
}

func auditMaxID(t *testing.T) int64 {
	var id int64
	_, err := db.GetEngine(t.Context()).Table("audit_event").Select("COALESCE(MAX(id), 0)").Get(&id)
	require.NoError(t, err)
	return id
}

// The repository's list of reviewers of an organization environment needs an approver of its own: the last one of it
// is reported, and a list nobody can approve from holds the deployments (NoReviewer). As in
// TestFindOrgEnvironmentLastApprovers, user 4 can approve in repository 3 of organization 3, user 5 in repository 5.
func TestEnvironmentAdditionReviewerChecks(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := audit_model.WithSystem(t.Context(), "test")
	require.NoError(t, db.Insert(ctx, &repo_model.RepoUnit{RepoID: 3, Type: unit.TypeActions}))
	require.NoError(t, db.Insert(ctx, &repo_model.Collaboration{RepoID: 3, UserID: 4, Mode: perm.AccessModeRead}))
	require.NoError(t, db.Insert(ctx, &repo_model.RepoUnit{RepoID: 5, Type: unit.TypeActions}))
	require.NoError(t, db.Insert(ctx, &repo_model.Collaboration{RepoID: 5, UserID: 5, Mode: perm.AccessModeRead}))
	require.NoError(t, db.Insert(ctx, &access_model.Access{RepoID: 5, UserID: 5, Mode: perm.AccessModeRead}))
	env := &actions_model.ActionEnvironment{OwnerID: 3, Name: "prod", AllRepos: true}
	require.NoError(t, actions_model.CreateEnvironment(ctx, env, []actions_model.ActionEnvironmentReviewer{{UserID: 4}}))
	require.NoError(t, actions_model.SaveEnvironmentAddition(ctx, env, 5, &actions_model.ActionEnvironmentAddition{}, []actions_model.ActionEnvironmentReviewer{{UserID: 5}}))

	found, err := FindEnvironmentLastApprovers(ctx, []int64{5})
	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Equal(t, env.ID, found[0].Env.ID)
	assert.EqualValues(t, 5, found[0].Repo.ID)
	assert.True(t, found[0].Addition)
	assert.Nil(t, found[0].Org)

	// in repository 3 the repository's list has nobody who can approve, the organization's has user 4
	require.NoError(t, actions_model.SaveEnvironmentAddition(ctx, env, 3, &actions_model.ActionEnvironmentAddition{}, []actions_model.ActionEnvironmentReviewer{{UserID: 5}}))
	repo3 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
	own, err := actions_model.FindEnvironmentReviewers(ctx, env.ID)
	require.NoError(t, err)
	merged, err := actions_model.WithRepoAddition(ctx, env, 3)
	require.NoError(t, err)
	added, err := actions_model.FindAdditionReviewers(ctx, merged.Addition.ID)
	require.NoError(t, err)
	check, err := CheckEnvironmentReviewers(ctx, repo3, nil, []*actions_model.ActionEnvironment{merged}, map[int64][]*actions_model.ActionEnvironmentReviewer{env.ID: append(own, added...)})
	require.NoError(t, err)
	assert.True(t, check.NoReviewer[env.ID])
	check, err = CheckEnvironmentReviewers(ctx, repo3, nil, []*actions_model.ActionEnvironment{env}, map[int64][]*actions_model.ActionEnvironmentReviewer{env.ID: own})
	require.NoError(t, err)
	assert.False(t, check.NoReviewer[env.ID], "the organization's list alone has an approver")
}
