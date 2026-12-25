// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package org

import (
	"forgejo.org/routers/api/v1/utils"
	"forgejo.org/services/context"
)

// ListOrgSecureFiles lists the Actions secure files of an organization
func ListOrgSecureFiles(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/actions/secure_files organization organizationListActionsSecureFiles
	// ---
	// summary: List the Actions secure files of an organization
	// description: Metadata only; the content of a secure file is never returned.
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: page
	//   in: query
	//   description: page number of results to return (1-based)
	//   type: integer
	// - name: limit
	//   in: query
	//   description: page size of results
	//   type: integer
	// responses:
	//   "200":
	//     "$ref": "#/responses/ActionSecureFileList"
	//   "404":
	//     "$ref": "#/responses/notFound"
	utils.ListSecureFiles(ctx, ctx.Org().Organization.ID, 0)
}

// GetOrgSecureFile returns the metadata of an Actions secure file of an organization
func GetOrgSecureFile(ctx *context.APIContext) {
	// swagger:operation GET /orgs/{org}/actions/secure_files/{filename} organization organizationGetActionsSecureFile
	// ---
	// summary: Get the metadata of an Actions secure file of an organization
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: filename
	//   in: path
	//   description: name of the secure file
	//   type: string
	//   required: true
	// responses:
	//   "200":
	//     "$ref": "#/responses/ActionSecureFile"
	//   "404":
	//     "$ref": "#/responses/notFound"
	utils.GetSecureFile(ctx, ctx.Org().Organization.ID, 0)
}

// PutOrgSecureFile uploads or replaces an Actions secure file of an organization
func PutOrgSecureFile(ctx *context.APIContext) {
	// swagger:operation PUT /orgs/{org}/actions/secure_files/{filename} organization organizationPutActionsSecureFile
	// ---
	// summary: Upload or replace an Actions secure file of an organization
	// description: The content is encrypted at rest and can only be downloaded by a running job, with its automatic
	//   token, through GET /actions/secure_files/{filename}.
	// consumes:
	// - multipart/form-data
	// produces:
	// - application/json
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: filename
	//   in: path
	//   description: name of the secure file
	//   type: string
	//   required: true
	// - name: file
	//   in: formData
	//   description: the content
	//   type: file
	//   required: true
	// - name: description
	//   in: formData
	//   description: what the file is for
	//   type: string
	// responses:
	//   "200":
	//     "$ref": "#/responses/ActionSecureFile"
	//   "201":
	//     "$ref": "#/responses/ActionSecureFile"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	utils.PutSecureFile(ctx, ctx.Org().Organization.ID, 0)
}

// DeleteOrgSecureFile deletes an Actions secure file of an organization
func DeleteOrgSecureFile(ctx *context.APIContext) {
	// swagger:operation DELETE /orgs/{org}/actions/secure_files/{filename} organization organizationDeleteActionsSecureFile
	// ---
	// summary: Delete an Actions secure file of an organization
	// parameters:
	// - name: org
	//   in: path
	//   description: name of the organization
	//   type: string
	//   required: true
	// - name: filename
	//   in: path
	//   description: name of the secure file
	//   type: string
	//   required: true
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "404":
	//     "$ref": "#/responses/notFound"
	utils.DeleteSecureFile(ctx, ctx.Org().Organization.ID, 0)
}
