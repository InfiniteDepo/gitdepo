// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package org

import (
	"forgejo.org/routers/api/v1/utils"
	"forgejo.org/services/context"
)

// EditAccessToken disables, enables or changes the IP allow-list of an access token of an organization
func EditAccessToken(ctx *context.APIContext) {
	// swagger:operation PATCH /orgs/{org}/tokens/{id} organization orgEditAccessToken
	// ---
	// summary: Disable, enable or change the IP allow-list of an access token of an organization (an agent's too)
	// description: A disabled token grants nothing until it is enabled again. Enabling it or changing its allow-list needs a credential of your own.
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
	//   description: id of the token
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditOwnedAccessTokenOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/AccessToken"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"

	if owner, ok := orgTokenOwner(ctx); ok {
		utils.EditOwnedAccessToken(ctx, owner, ctx.ParamsInt64(":id"))
	}
}

// EditProjectAccessToken disables, enables or changes the IP allow-list of an access token of a project
func EditProjectAccessToken(ctx *context.APIContext) {
	// swagger:operation PATCH /orgs/{org}/projects/{id}/tokens/{token_id} organization orgProjectEditAccessToken
	// ---
	// summary: Disable, enable or change the IP allow-list of an access token of a project (an agent's too)
	// description: A disabled token grants nothing until it is enabled again. Enabling it or changing its allow-list needs a credential of your own.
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
	//   description: id of the project
	//   type: integer
	//   format: int64
	//   required: true
	// - name: token_id
	//   in: path
	//   description: id of the token
	//   type: integer
	//   format: int64
	//   required: true
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/EditOwnedAccessTokenOption"
	// responses:
	//   "200":
	//     "$ref": "#/responses/AccessToken"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "409":
	//     "$ref": "#/responses/conflict"
	//   "422":
	//     "$ref": "#/responses/validationError"

	if owner, ok := projectTokenOwner(ctx); ok {
		utils.EditOwnedAccessToken(ctx, owner, ctx.ParamsInt64(":token_id"))
	}
}

// DisableAccessToken disables an access token of an organization
func DisableAccessToken(ctx *context.APIContext) {
	// swagger:operation POST /orgs/{org}/tokens/{id}/disable organization orgDisableAccessToken
	// ---
	// summary: Disable an access token of an organization
	// description: A disabled token grants nothing until it is enabled again (PATCH). Unlike enabling, this stays possible while the organization is archived and in read-only maintenance mode.
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the token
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

	if owner, ok := orgTokenOwner(ctx); ok {
		utils.DisableOwnedAccessToken(ctx, owner, ctx.ParamsInt64(":id"))
	}
}

// DisableProjectAccessToken disables an access token of a project
func DisableProjectAccessToken(ctx *context.APIContext) {
	// swagger:operation POST /orgs/{org}/projects/{id}/tokens/{token_id}/disable organization orgProjectDisableAccessToken
	// ---
	// summary: Disable an access token of a project
	// description: A disabled token grants nothing until it is enabled again (PATCH). Unlike enabling, this stays possible while the organization is archived and in read-only maintenance mode.
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: id
	//   in: path
	//   description: id of the project
	//   type: integer
	//   format: int64
	//   required: true
	// - name: token_id
	//   in: path
	//   description: id of the token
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

	if owner, ok := projectTokenOwner(ctx); ok {
		utils.DisableOwnedAccessToken(ctx, owner, ctx.ParamsInt64(":token_id"))
	}
}
