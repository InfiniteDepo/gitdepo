// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"errors"
	"net/http"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	org_model "forgejo.org/models/organization"
	user_model "forgejo.org/models/user"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/services/context"
)

// inheritedEnvironment returns the organization environment of the path that the repository of the request inherits;
// it answers the request itself (404) if there is none, also on the organization's routes.
func inheritedEnvironment(ctx *context.APIContext) *actions_model.ActionEnvironment {
	if ctx.Repo() == nil || ctx.Repo().Repository == nil {
		ctx.NotFound()
		return nil
	}
	env, err := actions_model.ResolveEnvironment(ctx, ctx.Repo().Repository.ID, ctx.Params("environment"))
	if errors.Is(err, actions_model.ErrEnvironmentNotFound) || err == nil && env.RepoID != 0 {
		ctx.NotFound()
		return nil
	} else if err != nil {
		ctx.InternalServerError(err)
		return nil
	}
	return env
}

// valuesEnvironment returns the environment whose secrets or variables the request names: one of the repository or
// organization of the request (environmentOfRepo), or, on a repository's routes, an organization environment it
// inherits, whose values there are the repository's own. With create, it makes sure the repository has an addition to
// the inherited environment to hold them.
func valuesEnvironment(ctx *context.APIContext, create bool) *actions_model.ActionEnvironment {
	ownerID, repoID := environmentScope(ctx)
	env, err := actions_model.GetEnvironmentByName(ctx, ownerID, repoID, ctx.Params("environment"))
	if err == nil {
		return env
	} else if !errors.Is(err, actions_model.ErrEnvironmentNotFound) {
		ctx.InternalServerError(err)
		return nil
	}
	if env = inheritedEnvironment(ctx); env == nil || !create {
		return env
	}
	if err := actions_model.EnsureEnvironmentAddition(ctx, env, repoID); errors.Is(err, util.ErrNotExist) {
		ctx.NotFound()
		return nil
	} else if err != nil {
		ctx.InternalServerError(err)
		return nil
	}
	return env
}

// toActionEnvironmentAddition converts what the repository adds to env (nothing if a is nil).
func toActionEnvironmentAddition(ctx *context.APIContext, a *actions_model.ActionEnvironmentAddition) (*api.ActionEnvironmentAddition, error) {
	out := &api.ActionEnvironmentAddition{Reviewers: []*api.ActionEnvironmentReviewer{}, RefPatterns: []*api.ActionEnvironmentRefPattern{}, RunnerLabels: []string{}}
	if a == nil {
		return out, nil
	}
	out.ReviewsRequired, out.WaitTimer = a.ReviewsRequired, a.WaitTimerMinutes
	if a.RunnerLabels != nil {
		out.RunnerLabels = a.RunnerLabels
	}
	for _, p := range a.RefPatterns {
		out.RefPatterns = append(out.RefPatterns, &api.ActionEnvironmentRefPattern{Type: p.Type, Pattern: p.Pattern})
	}
	reviewers, err := actions_model.FindAdditionReviewers(ctx, a.ID)
	if err != nil {
		return nil, err
	}
	var userIDs, teamIDs []int64
	for _, r := range reviewers {
		if r.TeamID > 0 {
			teamIDs = append(teamIDs, r.TeamID)
		} else {
			userIDs = append(userIDs, r.UserID)
		}
	}
	users, err := user_model.GetUsersByIDsWithBots(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	teams, err := db.GetByIDs(ctx, "id", teamIDs, &org_model.Team{})
	if err != nil {
		return nil, err
	}
	for _, r := range reviewers {
		if r.TeamID > 0 {
			name := ""
			if team, ok := teams[r.TeamID]; ok {
				name = team.Name
			}
			out.Reviewers = append(out.Reviewers, &api.ActionEnvironmentReviewer{Type: "team", ID: r.TeamID, Name: name})
		} else {
			_, u := user_model.GetUserFromMap(r.UserID, users)
			out.Reviewers = append(out.Reviewers, &api.ActionEnvironmentReviewer{Type: "user", ID: r.UserID, Name: u.Name})
		}
	}
	return out, nil
}

func respondAddition(ctx *context.APIContext, env *actions_model.ActionEnvironment) {
	a, err := actions_model.GetEnvironmentAddition(ctx, env.ID, ctx.Repo().Repository.ID)
	if err != nil {
		ctx.InternalServerError(err)
		return
	}
	out, err := toActionEnvironmentAddition(ctx, a)
	if err != nil {
		ctx.InternalServerError(err)
		return
	}
	ctx.JSON(http.StatusOK, out)
}

// GetActionEnvironmentAddition gets what a repository adds to an organization environment it inherits
func GetActionEnvironmentAddition(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/actions/environments/{environment}/additions repository repoGetActionEnvironmentAddition
	// ---
	// summary: Get what the repository adds to an organization environment it inherits (empty lists and 0 if nothing)
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repository
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repository
	//   type: string
	//   required: true
	// - name: environment
	//   in: path
	//   description: name of the organization environment, matched ignoring case
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/ActionEnvironmentAddition"
	//   "404":
	//     "$ref": "#/responses/notFound"
	if env := inheritedEnvironment(ctx); env != nil {
		respondAddition(ctx, env)
	}
}

// PutActionEnvironmentAddition replaces what a repository adds to an organization environment it inherits
func PutActionEnvironmentAddition(ctx *context.APIContext) {
	// swagger:operation PUT /repos/{owner}/{repo}/actions/environments/{environment}/additions repository repoPutActionEnvironmentAddition
	// ---
	// summary: Replace what the repository adds to an organization environment it inherits
	// description: >
	//   The additions only make the environment stricter for the repository's jobs: a deployment needs one approval
	//   from the organization's reviewers and one from these (a reviewer on both lists gives both), the longer wait
	//   timer counts, a ref must pass the organization's rule and match one of these patterns, and these runner labels
	//   are added. The repository's own secrets and variables of the environment are under its secrets and variables
	//   routes; the organization's win on a name. Every field is required. Only a person's own credential changes them:
	//   a request under sudo, with an OAuth2 grant or with an authorized integration is a 403.
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repository
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repository
	//   type: string
	//   required: true
	// - name: environment
	//   in: path
	//   description: name of the organization environment, matched ignoring case
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EnvironmentAdditionOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/ActionEnvironmentAddition"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	form := web.GetForm(ctx).(*api.EnvironmentAdditionOption)
	env := inheritedEnvironment(ctx)
	if env == nil {
		return
	}
	if form.Reviewers == nil || form.WaitTimer == nil || form.RefPatterns == nil || form.RunnerLabels == nil {
		ctx.Error(http.StatusUnprocessableEntity, "EnvironmentAdditionOption", "every field is required: reviewers, wait_timer, ref_patterns and runner_labels")
		return
	}
	a := &actions_model.ActionEnvironmentAddition{WaitTimerMinutes: *form.WaitTimer, RunnerLabels: form.RunnerLabels}
	for _, p := range form.RefPatterns {
		if p == nil {
			ctx.Error(http.StatusUnprocessableEntity, "ref_patterns", "invalid ref pattern")
			return
		}
		a.RefPatterns = append(a.RefPatterns, actions_model.EnvironmentRefPattern{Type: p.Type, Pattern: p.Pattern})
	}
	var userIDs, teamIDs []int64
	for _, r := range form.Reviewers {
		switch {
		case r != nil && r.Type == "user":
			userIDs = append(userIDs, r.ID)
		case r != nil && r.Type == "team":
			teamIDs = append(teamIDs, r.ID)
		default:
			ctx.Error(http.StatusUnprocessableEntity, "reviewers", "a reviewer has the type user or team")
			return
		}
	}
	err := actions_service.SaveEnvironmentAddition(ctx, ctx.Doer(), ctx.Repo().Repository, env, a, userIDs, teamIDs)
	switch {
	case errors.Is(err, util.ErrPermissionDenied):
		ctx.Error(http.StatusForbidden, "SaveEnvironmentAddition", err)
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Error(http.StatusUnprocessableEntity, "SaveEnvironmentAddition", err)
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound()
	case err != nil:
		ctx.InternalServerError(err)
	default:
		respondAddition(ctx, env)
	}
}

// DeleteActionEnvironmentAddition removes what a repository adds to an organization environment it inherits
func DeleteActionEnvironmentAddition(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/actions/environments/{environment}/additions repository repoDeleteActionEnvironmentAddition
	// ---
	// summary: Remove what the repository adds to an organization environment it inherits, with its own secrets and variables of it
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repository
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repository
	//   type: string
	//   required: true
	// - name: environment
	//   in: path
	//   description: name of the organization environment, matched ignoring case
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "423":
	//     "$ref": "#/responses/repoArchivedError"
	env := inheritedEnvironment(ctx)
	if env == nil {
		return
	}
	err := actions_service.DeleteEnvironmentAddition(ctx, ctx.Repo().Repository, env)
	switch {
	case errors.Is(err, util.ErrPermissionDenied):
		ctx.Error(http.StatusForbidden, "DeleteEnvironmentAddition", err)
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound()
	case err != nil:
		ctx.InternalServerError(err)
	default:
		ctx.Status(http.StatusNoContent)
	}
}
