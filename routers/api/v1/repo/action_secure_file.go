// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"net/http"

	"forgejo.org/routers/api/v1/utils"
	"forgejo.org/services/auth"
	"forgejo.org/services/context"
)

// SecureFileToken refuses a public-only token and the credentials others hold for the user (OAuth2 grants,
// authorized integrations), as the organization's secure files do (org.EnvironmentToken).
func SecureFileToken(ctx *context.APIContext) {
	if ctx.PublicOnly() || !auth.IsHeldByUser(ctx.Authentication()) {
		ctx.Error(http.StatusForbidden, "SecureFileToken", "this credential can't manage secure files")
	}
}

// ListRepoSecureFiles lists the Actions secure files of a repository
func ListRepoSecureFiles(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/actions/secure_files repository repositoryListActionsSecureFiles
	// ---
	// summary: List the Actions secure files of a repository
	// description: Metadata only; the content of a secure file is never returned.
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
	utils.ListSecureFiles(ctx, 0, ctx.Repo().Repository.ID)
}

// GetRepoSecureFile returns the metadata of an Actions secure file of a repository
func GetRepoSecureFile(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/actions/secure_files/{filename} repository repositoryGetActionsSecureFile
	// ---
	// summary: Get the metadata of an Actions secure file of a repository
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
	utils.GetSecureFile(ctx, 0, ctx.Repo().Repository.ID)
}

// PutRepoSecureFile uploads or replaces an Actions secure file of a repository
func PutRepoSecureFile(ctx *context.APIContext) {
	// swagger:operation PUT /repos/{owner}/{repo}/actions/secure_files/{filename} repository repositoryPutActionsSecureFile
	// ---
	// summary: Upload or replace an Actions secure file of a repository
	// description: The content is encrypted at rest and can only be downloaded by a running job, with its automatic
	//   token, through GET /actions/secure_files/{filename}.
	// consumes:
	// - multipart/form-data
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
	utils.PutSecureFile(ctx, 0, ctx.Repo().Repository.ID)
}

// DeleteRepoSecureFile deletes an Actions secure file of a repository
func DeleteRepoSecureFile(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/actions/secure_files/{filename} repository repositoryDeleteActionsSecureFile
	// ---
	// summary: Delete an Actions secure file of a repository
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
	utils.DeleteSecureFile(ctx, 0, ctx.Repo().Repository.ID)
}
