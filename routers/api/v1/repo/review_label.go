// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"slices"

	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	"forgejo.org/routers/api/v1/utils"
	"forgejo.org/services/context"
)

// ListReviewLabels lists the review labels of a repository, with those of its organization
func ListReviewLabels(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/review_labels repository repoListReviewLabels
	// ---
	// summary: List the review labels of a repository, with those of its organization
	// description: The voters of a label are shown only to those who manage it (repository admins, organization owners).
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/ReviewLabelList"
	//   "404":
	//     "$ref": "#/responses/notFound"

	labels, err := issues_model.GetReviewLabels(ctx, ctx.Repo().Repository)
	if err == nil {
		err = hideReviewLabelVoters(ctx, labels)
	}
	utils.WriteReviewLabels(ctx, labels, err)
}

// hideReviewLabelVoters clears the voters of the labels the doer doesn't manage: repository labels for those who
// aren't repository admins, organization labels for those who aren't organization owners or whose token is limited to
// public or some repositories.
func hideReviewLabelVoters(ctx *context.APIContext, labels []*issues_model.ReviewLabel) error {
	orgOwner := false
	if ctx.Doer() != nil && utils.IsOrgWideToken(ctx) && ctx.Repo().Owner.IsOrganization() && slices.ContainsFunc(labels, func(l *issues_model.ReviewLabel) bool { return l.RepoID == 0 }) {
		var err error
		if orgOwner, err = organization.OrgFromUser(ctx.Repo().Owner).IsActingOwner(ctx, ctx.Doer()); err != nil {
			return err
		}
	}
	for _, l := range labels {
		if (l.RepoID != 0 && !ctx.Repo().IsAdmin()) || (l.RepoID == 0 && !orgOwner) {
			l.Voters = nil
		}
	}
	return nil
}

// CreateReviewLabel creates a review label of a repository
func CreateReviewLabel(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/review_labels repository repoCreateReviewLabel
	// ---
	// summary: Create a review label of a repository
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/ReviewLabelOption"
	// responses:
	//   "201":
	//     "$ref": "#/responses/ReviewLabel"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"

	utils.SaveReviewLabel(ctx, 0, ctx.Repo().Repository.ID, reviewLabelOrg(ctx), 0)
}

// EditReviewLabel replaces a review label of a repository
func EditReviewLabel(ctx *context.APIContext) {
	// swagger:operation PUT /repos/{owner}/{repo}/review_labels/{id} repository repoEditReviewLabel
	// ---
	// summary: Replace a review label of a repository
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the review label
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/ReviewLabelOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/ReviewLabel"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"

	utils.SaveReviewLabel(ctx, 0, ctx.Repo().Repository.ID, reviewLabelOrg(ctx), ctx.ParamsInt64(":id"))
}

// DeleteReviewLabel deletes a review label of a repository with its votes
func DeleteReviewLabel(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/review_labels/{id} repository repoDeleteReviewLabel
	// ---
	// summary: Delete a review label of a repository with its votes
	// produces:
	// - application/json
	// parameters:
	// - name: owner
	//   in: path
	//   description: owner of the repo
	//   type: string
	//   required: true
	// - name: repo
	//   in: path
	//   description: name of the repo
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the review label
	//   type: integer
	//   format: int64
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"

	utils.DeleteReviewLabel(ctx, 0, ctx.Repo().Repository.ID, ctx.ParamsInt64(":id"))
}

// reviewLabelOrg returns the organization whose teams may vote on a label of the repository, 0 for a user's.
func reviewLabelOrg(ctx *context.APIContext) int64 {
	if ctx.Repo().Owner.IsOrganization() {
		return ctx.Repo().Owner.ID
	}
	return 0
}
