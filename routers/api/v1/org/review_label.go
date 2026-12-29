// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package org

import (
	issues_model "forgejo.org/models/issues"
	"forgejo.org/routers/api/v1/utils"
	"forgejo.org/services/context"
)

// ListReviewLabels lists the review labels of an organization
func ListReviewLabels(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/review_labels organization orgListReviewLabels
	// ---
	// summary: List the review labels of an organization
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/ReviewLabelList"
	//   "404":
	//     "$ref": "#/responses/notFound"

	labels, err := issues_model.FindOwnReviewLabels(ctx, ctx.Org().Organization.ID, 0)
	if !utils.IsOrgWideToken(ctx) { // a token limited to public or some repositories sees no members of the organization
		for _, l := range labels {
			l.Voters = nil
		}
	}
	utils.WriteReviewLabels(ctx, labels, err)
}

// CreateReviewLabel creates a review label of an organization
func CreateReviewLabel(ctx *context.APIContext) {
	// swagger:operation POST /orgs/{org}/review_labels organization orgCreateReviewLabel
	// ---
	// summary: Create a review label of an organization
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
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

	if !orgWideToken(ctx) {
		return
	}
	utils.SaveReviewLabel(ctx, ctx.Org().Organization.ID, 0, ctx.Org().Organization.ID, 0)
}

// EditReviewLabel replaces a review label of an organization
func EditReviewLabel(ctx *context.APIContext) {
	// swagger:operation PUT /orgs/{org}/review_labels/{id} organization orgEditReviewLabel
	// ---
	// summary: Replace a review label of an organization
	// consumes:
	// - application/json
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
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

	if !orgWideToken(ctx) {
		return
	}
	utils.SaveReviewLabel(ctx, ctx.Org().Organization.ID, 0, ctx.Org().Organization.ID, ctx.ParamsInt64(":id"))
}

// DeleteReviewLabel deletes a review label of an organization with its votes
func DeleteReviewLabel(ctx *context.APIContext) {
	// swagger:operation DELETE /orgs/{org}/review_labels/{id} organization orgDeleteReviewLabel
	// ---
	// summary: Delete a review label of an organization with its votes
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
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

	if !orgWideToken(ctx) {
		return
	}
	utils.DeleteReviewLabel(ctx, ctx.Org().Organization.ID, 0, ctx.ParamsInt64(":id"))
}
