// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/models/unittest"
	api "forgejo.org/modules/structs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What a repository of org3 adds to an organization environment it inherits, through the web page and the API.
func TestActionsEnvironmentAdditions(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		ctx := db.DefaultContext
		scopes := []auth_model.AccessTokenScope{auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteOrganization}
		token := getUserToken(t, "user2", scopes...)
		owner := loginUser(t, "user2")

		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/orgs/org3/repos", &api.CreateRepoOption{Name: "addenv", AutoInit: true, DefaultBranch: "main"}).AddTokenAuth(token), http.StatusCreated)
		repo, err := repo_model.GetRepositoryByOwnerAndName(ctx, "org3", "addenv")
		require.NoError(t, err)
		MakeRequest(t, NewRequestWithJSON(t, "PUT", "/api/v1/orgs/org3/actions/environments/prod", envRules(api.CreateOrUpdateEnvironmentOption{
			RepositorySelection: "all", WaitTimer: new(5), Reviewers: []*api.ActionEnvironmentReviewer{{Type: "user", ID: 2}},
		})).AddTokenAuth(token), http.StatusCreated)
		MakeRequest(t, NewRequestWithJSON(t, "PUT", "/api/v1/repos/org3/addenv/collaborators/user4", &api.AddCollaboratorOption{Permission: new("read")}).AddTokenAuth(token), http.StatusNoContent)
		env, err := actions_model.GetEnvironmentByName(ctx, 3, 0, "prod")
		require.NoError(t, err)

		repoBase := "/org3/addenv/settings/actions/environments"
		link := fmt.Sprintf("%s/%d/additions", repoBase, env.ID)
		apiLink := "/api/v1/repos/org3/addenv/actions/environments/prod/additions"

		t.Run("web", func(t *testing.T) {
			body := owner.MakeRequest(t, NewRequest(t, "GET", repoBase), http.StatusOK).Body.String()
			assert.Contains(t, body, link)
			owner.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK)

			// a repository's own environment has no additions page
			owner.MakeRequest(t, NewRequestWithURLValues(t, "POST", repoBase+"/new", url.Values{"name": {"own"}, "ref_policy": {"0"}, "wait_timer": {"0"}}), http.StatusSeeOther)
			own, err := actions_model.GetEnvironmentByName(ctx, 0, repo.ID, "own")
			require.NoError(t, err)
			owner.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("%s/%d/additions", repoBase, own.ID)), http.StatusNotFound)

			// a collaborator without admin access can't see it
			loginUser(t, "user5").MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)

			since := auditMaxID(t)
			owner.MakeRequest(t, NewRequestWithURLValues(t, "POST", link, url.Values{
				"wait_timer": {"10"}, "reviewers": {"user:4"}, "pattern_type": {"branch"}, "pattern": {"main"}, "runner_labels": {"secure"},
			}), http.StatusSeeOther)
			a, err := actions_model.GetEnvironmentAddition(ctx, env.ID, repo.ID)
			require.NoError(t, err)
			require.NotNil(t, a)
			assert.Equal(t, 10, a.WaitTimerMinutes)
			assert.True(t, a.ReviewsRequired)
			assert.Equal(t, []string{"secure"}, a.RunnerLabels)
			unittest.AssertCount(t, &actions_model.ActionEnvironmentReviewer{AdditionID: a.ID}, 1)
			unittest.AssertCount(t, &actions_model.ActionEnvironmentReviewer{EnvironmentID: env.ID}, 1) // the organization's own
			e := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "repo.actions_env.updated"}, fmt.Sprintf("id > %d", since))
			assert.Equal(t, repo.ID, e.RepoID)

			body = owner.MakeRequest(t, NewRequest(t, "GET", repoBase), http.StatusOK).Body.String()
			assert.Contains(t, body, "This repository adds:")

			// the repository's secret of the inherited environment
			owner.MakeRequest(t, NewRequestWithURLValues(t, "POST", link+"/secrets", url.Values{"name": {"REPO_KEY"}, "data": {"v"}}), http.StatusOK)
			s := unittest.AssertExistsAndLoadBean(t, &secret_model.Secret{EnvironmentID: env.ID, Name: "REPO_KEY"})
			assert.Equal(t, repo.ID, s.RepoID)
			assert.Zero(t, s.OwnerID)
		})

		t.Run("API", func(t *testing.T) {
			var out api.ActionEnvironmentAddition
			DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", apiLink).AddTokenAuth(token), http.StatusOK), &out)
			assert.Equal(t, 10, out.WaitTimer)
			assert.Equal(t, []string{"secure"}, out.RunnerLabels)
			require.Len(t, out.Reviewers, 1)
			assert.Equal(t, "user4", out.Reviewers[0].Name)

			opt := api.EnvironmentAdditionOption{
				Reviewers: []*api.ActionEnvironmentReviewer{}, WaitTimer: new(2),
				RefPatterns:  []*api.ActionEnvironmentRefPattern{{Type: "tag", Pattern: "v*"}},
				RunnerLabels: []string{},
			}
			DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "PUT", apiLink, opt).AddTokenAuth(token), http.StatusOK), &out)
			assert.Equal(t, 2, out.WaitTimer)
			assert.False(t, out.ReviewsRequired)
			assert.Empty(t, out.Reviewers)
			assert.Equal(t, []*api.ActionEnvironmentRefPattern{{Type: "tag", Pattern: "v*"}}, out.RefPatterns)

			// a reviewer without access to the repository is refused
			opt.Reviewers = []*api.ActionEnvironmentReviewer{{Type: "user", ID: 5}}
			MakeRequest(t, NewRequestWithJSON(t, "PUT", apiLink, opt).AddTokenAuth(token), http.StatusUnprocessableEntity)

			// the repository's values of the inherited environment
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/org3/addenv/actions/environments/prod/variables/REPO_VAR", api.CreateVariableOption{Value: "x"}).AddTokenAuth(token), http.StatusNoContent)
			v := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionVariable{EnvironmentID: env.ID, Name: "REPO_VAR"})
			assert.Equal(t, repo.ID, v.RepoID)

			// a repository environment or an unknown one has none
			MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/org3/addenv/actions/environments/own/additions").AddTokenAuth(token), http.StatusNotFound)
			MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/org3/addenv/actions/environments/none/additions").AddTokenAuth(token), http.StatusNotFound)
			MakeRequest(t, NewRequestWithJSON(t, "PUT", apiLink, opt).AddTokenAuth(getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository)), http.StatusForbidden)

			// deleting it removes the repository's values too, never the organization's environment
			MakeRequest(t, NewRequest(t, "DELETE", apiLink).AddTokenAuth(token), http.StatusNoContent)
			unittest.AssertNotExistsBean(t, &actions_model.ActionEnvironmentAddition{EnvironmentID: env.ID, RepoID: repo.ID})
			unittest.AssertNotExistsBean(t, &secret_model.Secret{EnvironmentID: env.ID, Name: "REPO_KEY"})
			unittest.AssertNotExistsBean(t, &actions_model.ActionVariable{EnvironmentID: env.ID, Name: "REPO_VAR"})
			unittest.AssertExistsAndLoadBean(t, &actions_model.ActionEnvironment{ID: env.ID})
			MakeRequest(t, NewRequest(t, "DELETE", apiLink).AddTokenAuth(token), http.StatusNoContent) // nothing left to remove
		})
	})
}
