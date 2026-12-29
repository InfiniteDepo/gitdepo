// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"testing"

	"forgejo.org/models/db"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/builder"
)

// Organization 3 owns repositories 3, 5 and 32; user 2 owns repository 1; user 4 is a member of team 2 of organization 3.

func TestEnvironmentAdditionMerge(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := auditCtx()
	prod := &ActionEnvironment{
		OwnerID: 3, Name: "prod", AllRepos: true, WaitTimerMinutes: 10, RunnerLabels: []string{"secure"},
		RefPolicy: EnvironmentRefPatterns, RefPatterns: []EnvironmentRefPattern{{Type: EnvironmentPatternBranch, Pattern: "release/*"}},
	}
	require.NoError(t, CreateEnvironment(ctx, prod, []ActionEnvironmentReviewer{{UserID: 2}}))
	since := auditMax(t)

	// nothing added: the environment as it is
	env, err := WithRepoAddition(ctx, prod, 3)
	require.NoError(t, err)
	assert.Same(t, prod, env)
	own, repo := env.RequiredReviewLists()
	assert.True(t, own)
	assert.False(t, repo)

	a := &ActionEnvironmentAddition{
		WaitTimerMinutes: 5, RunnerLabels: []string{"secure", "eu"},
		RefPatterns: []EnvironmentRefPattern{{Type: EnvironmentPatternBranch, Pattern: "release/2*"}},
	}
	require.NoError(t, SaveEnvironmentAddition(ctx, prod, 3, a, []ActionEnvironmentReviewer{{UserID: 4}, {UserID: 5}}))
	require.NotZero(t, a.ID)
	env, err = WithRepoAddition(ctx, prod, 3)
	require.NoError(t, err)
	assert.Equal(t, 10, env.WaitTimerMinutes, "the longer timer counts")
	assert.Equal(t, []string{"secure", "eu"}, env.RunnerLabels, "the union of the labels")
	assert.Equal(t, []string{"secure"}, prod.RunnerLabels, "the environment itself is not changed")
	own, repo = env.RequiredReviewLists()
	assert.True(t, own)
	assert.True(t, repo)
	assert.True(t, env.AllowsRef("refs/heads/release/2.4"))
	assert.True(t, env.Addition.AllowsRef("refs/heads/release/2.4"))
	assert.False(t, env.Addition.AllowsRef("refs/heads/release/1.0"), "narrower than the organization's patterns")
	assert.False(t, env.Addition.AllowsRef("refs/tags/release/2.4"))

	// another repository of the organization is not touched
	other, err := WithRepoAddition(ctx, prod, 5)
	require.NoError(t, err)
	assert.Nil(t, other.Addition)
	assert.Equal(t, 10, other.WaitTimerMinutes)

	// a longer timer of the repository counts; the environment's reviewers stay off the repository's
	a.WaitTimerMinutes = 30
	require.NoError(t, SaveEnvironmentAddition(ctx, prod, 3, a, []ActionEnvironmentReviewer{{UserID: 4}}))
	env, err = WithRepoAddition(ctx, prod, 3)
	require.NoError(t, err)
	assert.Equal(t, 30, env.WaitTimerMinutes)
	reviewers, err := FindEnvironmentReviewers(ctx, prod.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"user:2"}, reviewerKeys(reviewers), "the repository's reviewers are not the organization's")
	byEnv, err := FindReviewersOfEnvironments(ctx, []int64{prod.ID})
	require.NoError(t, err)
	assert.Len(t, byEnv[prod.ID], 1)
	added, err := FindAdditionReviewers(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"user:4"}, reviewerKeys(added))

	// a repository environment is never merged
	repoEnv := &ActionEnvironment{RepoID: 1, Name: "staging"}
	require.NoError(t, CreateEnvironment(ctx, repoEnv, nil))
	merged, err := WithRepoAddition(ctx, repoEnv, 1)
	require.NoError(t, err)
	assert.Same(t, repoEnv, merged)

	// invalid rules are refused as an environment's
	require.ErrorIs(t, SaveEnvironmentAddition(ctx, prod, 3, &ActionEnvironmentAddition{WaitTimerMinutes: -1}, nil), util.ErrInvalidArgument)
	require.ErrorIs(t, SaveEnvironmentAddition(ctx, prod, 3, &ActionEnvironmentAddition{RefPatterns: []EnvironmentRefPattern{{Type: "x", Pattern: "a"}}}, nil), util.ErrInvalidArgument)
	// only to an organization environment that applies to the repository
	require.ErrorIs(t, SaveEnvironmentAddition(ctx, prod, 1, &ActionEnvironmentAddition{}, nil), ErrEnvironmentNotFound)
	require.ErrorIs(t, SaveEnvironmentAddition(ctx, repoEnv, 1, &ActionEnvironmentAddition{}, nil), ErrEnvironmentNotFound)

	var actions []string
	for _, e := range auditEntries(t, since) {
		actions = append(actions, e.Action)
		if e.Action == "repo.actions_env.updated" {
			assert.EqualValues(t, 3, e.RepoID, "recorded under the repository")
			assert.Equal(t, true, entryData(t, e)["addition"])
		}
	}
	assert.Equal(t, []string{"repo.actions_env.updated", "repo.actions_env.updated", "repo.actions_env.created"}, actions)
}

func TestEnvironmentAdditionValues(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := auditCtx()
	prod := &ActionEnvironment{OwnerID: 3, Name: "prod"}
	require.NoError(t, CreateEnvironment(ctx, prod, nil))
	require.NoError(t, UpdateEnvironment(ctx, &ActionEnvironment{ID: prod.ID, OwnerID: 3, Name: "prod", RepoIDs: []int64{3, 5}}, nil))

	// the repository's own values of the environment need its addition
	_, err := secret_model.InsertEncryptedEnvironmentSecret(ctx, 0, 3, prod.ID, "token", "repo-value")
	require.ErrorIs(t, err, ErrEnvironmentNotFound)
	require.ErrorIs(t, EnsureEnvironmentAddition(ctx, prod, 1), ErrEnvironmentNotFound, "not a repository the environment applies to")
	require.NoError(t, EnsureEnvironmentAddition(ctx, prod, 3))
	require.NoError(t, EnsureEnvironmentAddition(ctx, prod, 3), "once")
	unittest.AssertCount(t, &ActionEnvironmentAddition{EnvironmentID: prod.ID}, 1)
	_, err = secret_model.InsertEncryptedEnvironmentSecret(ctx, 0, 3, prod.ID, "token", "repo-value")
	require.NoError(t, err)
	_, err = InsertEnvironmentVariable(ctx, 0, 3, prod.ID, "color", "blue")
	require.NoError(t, err)
	fetched, err := secret_model.FetchEnvironmentSecrets(ctx, 0, 3, prod.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"TOKEN": "repo-value"}, fetched)
	fetched, err = secret_model.FetchEnvironmentSecrets(ctx, 3, 0, prod.ID)
	require.NoError(t, err)
	assert.Empty(t, fetched, "not the organization's")

	// removing the addition removes the values; so does deleting the environment, for the other repository
	require.NoError(t, DeleteEnvironmentAddition(ctx, prod, 3))
	unittest.AssertNotExistsBean(t, &secret_model.Secret{RepoID: 3, EnvironmentID: prod.ID})
	unittest.AssertNotExistsBean(t, &ActionVariable{RepoID: 3, EnvironmentID: prod.ID})
	unittest.AssertNotExistsBean(t, &ActionEnvironmentAddition{EnvironmentID: prod.ID})

	a := &ActionEnvironmentAddition{WaitTimerMinutes: 1}
	require.NoError(t, SaveEnvironmentAddition(ctx, prod, 5, a, []ActionEnvironmentReviewer{{UserID: 4}}))
	_, err = secret_model.InsertEncryptedEnvironmentSecret(ctx, 0, 5, prod.ID, "token", "repo-value")
	require.NoError(t, err)
	require.NoError(t, DeleteEnvironment(ctx, prod, func(context.Context) error { return nil }))
	unittest.AssertNotExistsBean(t, &ActionEnvironmentAddition{EnvironmentID: prod.ID})
	unittest.AssertNotExistsBean(t, &ActionEnvironmentReviewer{AdditionID: a.ID})
	unittest.AssertNotExistsBean(t, &secret_model.Secret{RepoID: 5, EnvironmentID: prod.ID})
}

// tickedEnvironmentReference adds a secret reference of the repository to the environment, ticked for a job of it.
func tickedEnvironmentReference(t *testing.T, repoID, environmentID int64) *secret_model.ReferenceTick {
	t.Helper()
	s := &secret_model.Secret{RepoID: repoID, EnvironmentID: environmentID, Name: "VAULT_REF", Reference: &secret_model.Reference{
		Provider: secret_model.ProviderAzureKeyVault, Vault: "https://kv1.vault.azure.net", Name: "db-password",
	}}
	require.NoError(t, db.Insert(t.Context(), s))
	tick := &secret_model.ReferenceTick{RepoID: repoID, WorkflowPath: ".forgejo/workflows/deploy.yml", JobID: "deploy", SecretID: s.ID, TickedBy: 2}
	require.NoError(t, db.Insert(t.Context(), tick))
	return tick
}

func TestDeleteEnvironmentAdditionsOfRepo(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := auditCtx()
	prod := &ActionEnvironment{OwnerID: 3, Name: "prod", AllRepos: true}
	require.NoError(t, CreateEnvironment(ctx, prod, []ActionEnvironmentReviewer{{UserID: 2}}))
	for _, repoID := range []int64{3, 5} {
		require.NoError(t, SaveEnvironmentAddition(ctx, prod, repoID, &ActionEnvironmentAddition{}, []ActionEnvironmentReviewer{{UserID: 4}}))
		_, err := InsertEnvironmentVariable(ctx, 0, repoID, prod.ID, "color", "blue")
		require.NoError(t, err)
	}
	gone, kept := tickedEnvironmentReference(t, 3, prod.ID), tickedEnvironmentReference(t, 5, prod.ID)
	_, _, err := DeleteEnvironmentAdditions(ctx, builder.Eq{"repo_id": 3})
	require.NoError(t, err)
	unittest.AssertNotExistsBean(t, &secret_model.ReferenceTick{ID: gone.ID}) // no tick outlives its secret
	unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceTick{ID: kept.ID})
	unittest.AssertCount(t, &ActionEnvironmentAddition{EnvironmentID: prod.ID}, 1)
	unittest.AssertNotExistsBean(t, &ActionVariable{RepoID: 3, EnvironmentID: prod.ID})
	unittest.AssertExistsAndLoadBean(t, &ActionVariable{RepoID: 5, EnvironmentID: prod.ID})
	unittest.AssertCount(t, &ActionEnvironmentReviewer{UserID: 4}, 1)
	unittest.AssertCount(t, &ActionEnvironmentReviewer{UserID: 2, EnvironmentID: prod.ID}, 1) // the environment's own stay
}

// An organization environment that stops applying to a repository takes the repository's addition and values with it,
// a reviewer deleted from an addition is recorded under the repository, and an addition makes only its repository's
// deployments stale.
func TestEnvironmentAdditionCleanup(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := auditCtx()
	prod := &ActionEnvironment{OwnerID: 3, Name: "prod"}
	require.NoError(t, CreateEnvironment(ctx, prod, nil))
	selectRepos := func(ids ...int64) {
		require.NoError(t, UpdateEnvironment(ctx, &ActionEnvironment{ID: prod.ID, OwnerID: 3, Name: "prod", RepoIDs: ids}, nil))
	}
	selectRepos(3, 5)
	for _, repoID := range []int64{3, 5} {
		require.NoError(t, SaveEnvironmentAddition(ctx, prod, repoID, &ActionEnvironmentAddition{WaitTimerMinutes: 1}, []ActionEnvironmentReviewer{{UserID: 4}}))
		_, err := secret_model.InsertEncryptedEnvironmentSecret(ctx, 0, repoID, prod.ID, "token", "repo-value")
		require.NoError(t, err)
		_, err = InsertEnvironmentVariable(ctx, 0, repoID, prod.ID, "color", "blue")
		require.NoError(t, err)
	}

	t.Run("deselected repository", func(t *testing.T) {
		since := auditMax(t)
		gone, kept := tickedEnvironmentReference(t, 3, prod.ID), tickedEnvironmentReference(t, 5, prod.ID)
		selectRepos(5)
		unittest.AssertNotExistsBean(t, &secret_model.ReferenceTick{ID: gone.ID})
		unittest.AssertExistsAndLoadBean(t, &secret_model.ReferenceTick{ID: kept.ID})
		unittest.AssertNotExistsBean(t, &ActionEnvironmentAddition{EnvironmentID: prod.ID, RepoID: 3})
		unittest.AssertNotExistsBean(t, &secret_model.Secret{RepoID: 3, EnvironmentID: prod.ID})
		unittest.AssertNotExistsBean(t, &ActionVariable{RepoID: 3, EnvironmentID: prod.ID})
		unittest.AssertCount(t, &ActionEnvironmentReviewer{UserID: 4}, 1)
		unittest.AssertExistsAndLoadBean(t, &ActionEnvironmentAddition{EnvironmentID: prod.ID, RepoID: 5})
		var deleted []map[string]any
		for _, e := range auditEntries(t, since) {
			if e.Action == "repo.actions_env.deleted" {
				assert.EqualValues(t, 3, e.RepoID)
				deleted = append(deleted, entryData(t, e))
			}
		}
		require.Len(t, deleted, 1)
		assert.Equal(t, true, deleted[0]["addition"])
		assert.Equal(t, map[string]any{"secrets": float64(2), "variables": float64(1)}, deleted[0]["counts"])

		// selected again, it starts with nothing
		selectRepos(3, 5)
		unittest.AssertNotExistsBean(t, &ActionEnvironmentAddition{EnvironmentID: prod.ID, RepoID: 3})
		unittest.AssertNotExistsBean(t, &secret_model.Secret{RepoID: 3, EnvironmentID: prod.ID})
	})

	t.Run("deployments of the repository only become stale", func(t *testing.T) {
		stored, err := GetEnvironmentByID(ctx, 3, 0, prod.ID)
		require.NoError(t, err)
		for i, repoID := range []int64{3, 5} {
			_, err := db.GetEngine(ctx).NoAutoTime().Insert(&ActionDeployment{
				RepoID: repoID, EnvironmentID: prod.ID, RunID: 9000 + repoID, JobID: 9000 + int64(i), Attempt: 1,
				Status: DeploymentWaitingReview, Updated: stored.Updated + 100,
			})
			require.NoError(t, err)
		}
		stale := func() []int64 {
			var repos []int64
			require.NoError(t, db.GetEngine(ctx).Table("action_deployment").Where(builder.Expr(staleDeployment, DeploymentWaitingTimer, DeploymentWaitingReview)).
				Cols("repo_id").OrderBy("repo_id").Find(&repos))
			return repos
		}
		assert.Empty(t, stale())
		require.NoError(t, SaveEnvironmentAddition(ctx, prod, 5, &ActionEnvironmentAddition{WaitTimerMinutes: 7}, []ActionEnvironmentReviewer{{UserID: 4}}))
		after, err := GetEnvironmentByID(ctx, 3, 0, prod.ID)
		require.NoError(t, err)
		assert.Equal(t, stored.Updated, after.Updated, "the organization environment's update time stays")
		// the save stamped the addition with the real clock; move it past the deployments' time
		_, err = db.GetEngine(ctx).Exec("UPDATE action_environment_addition SET updated = ? WHERE environment_id = ? AND repo_id = 5", stored.Updated+200, prod.ID)
		require.NoError(t, err)
		assert.Equal(t, []int64{5}, stale())
		require.NoError(t, TouchStaleDeployments(ctx, 9005))
		assert.Empty(t, stale())
		d := unittest.AssertExistsAndLoadBean(t, &ActionDeployment{RunID: 9005})
		assert.Equal(t, stored.Updated+200, d.Updated, "the later of the two times")
	})

	t.Run("deleted reviewer of an addition", func(t *testing.T) {
		since := auditMax(t)
		require.NoError(t, RemoveReviewers(ctx, UserReviewerCond(4)))
		unittest.AssertNotExistsBean(t, &ActionEnvironmentReviewer{UserID: 4})
		entries := auditEntries(t, since)
		require.Len(t, entries, 1)
		assert.Equal(t, "repo.actions_env.updated", entries[0].Action)
		assert.EqualValues(t, 5, entries[0].RepoID)
		data := entryData(t, entries[0])
		assert.Equal(t, true, data["addition"])
		assert.Equal(t, []any{"user:4"}, data["reviewers_removed"])
	})

	t.Run("deleted addition decides its deployments again", func(t *testing.T) {
		require.NoError(t, SaveEnvironmentAddition(ctx, prod, 3, &ActionEnvironmentAddition{WaitTimerMinutes: 9}, nil))
		// the environment, the addition and the deployment of repository 3 all changed in the past, in that order
		now := timeutil.TimeStampNow()
		_, err := db.GetEngine(ctx).Exec("UPDATE action_environment SET updated = ? WHERE id = ?", now-1000, prod.ID)
		require.NoError(t, err)
		_, err = db.GetEngine(ctx).Exec("UPDATE action_environment_addition SET updated = ? WHERE environment_id = ?", now-1000, prod.ID)
		require.NoError(t, err)
		_, err = db.GetEngine(ctx).Exec("UPDATE action_deployment SET updated = ?", now-500)
		require.NoError(t, err)
		stale := func() int64 {
			n, err := db.GetEngine(ctx).Table("action_deployment").Where(builder.Expr(staleDeployment, DeploymentWaitingTimer, DeploymentWaitingReview)).And("repo_id = 3").Count()
			require.NoError(t, err)
			return n
		}
		require.Zero(t, stale())
		require.NoError(t, DeleteEnvironmentAddition(ctx, prod, 3))
		assert.EqualValues(t, 1, stale(), "the due-deployments task decides it again if the pass after the commit fails")
	})

	t.Run("deleted environment counts the repositories' values", func(t *testing.T) {
		since := auditMax(t)
		require.NoError(t, DeleteEnvironment(ctx, prod, func(context.Context) error { return nil }))
		var data map[string]any
		for _, e := range auditEntries(t, since) {
			if e.Action == "org.actions_env.deleted" {
				data = entryData(t, e)
			}
		}
		require.NotNil(t, data)
		assert.Equal(t, map[string]any{"secrets": float64(0), "variables": float64(0), "repo_secrets": float64(2), "repo_variables": float64(1)}, data["counts"])
	})
}
