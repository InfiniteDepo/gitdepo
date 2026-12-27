// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"forgejo.org/routers/api/v1/utils"
	"forgejo.org/services/context"
)

// EditAccessToken disables, enables or changes the IP allow-list of an access token of a repository
func EditAccessToken(ctx *context.APIContext) {
	// swagger:operation PATCH /repos/{owner}/{repo}/tokens/{id} repository repoEditAccessToken
	// ---
	// summary: Disable, enable or change the IP allow-list of an access token of a repository
	// description: A disabled token grants nothing until it is enabled again. Enabling it or changing its allow-list needs a credential of your own.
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

	utils.EditOwnedAccessToken(ctx, repoTokenOwner(ctx), ctx.ParamsInt64(":id"))
}

// DisableAccessToken disables an access token of a repository
func DisableAccessToken(ctx *context.APIContext) {
	// swagger:operation POST /repos/{owner}/{repo}/tokens/{id}/disable repository repoDisableAccessToken
	// ---
	// summary: Disable an access token of a repository
	// description: A disabled token grants nothing until it is enabled again (PATCH). Unlike enabling, this stays possible while the organization is archived and in read-only maintenance mode.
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

	utils.DisableOwnedAccessToken(ctx, repoTokenOwner(ctx), ctx.ParamsInt64(":id"))
}
