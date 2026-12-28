// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"errors"
	"net/http"

	secret_model "forgejo.org/models/secret"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/routers/api/v1/utils"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/services/auth"
	"forgejo.org/services/context"

	"xorm.io/builder"
)

// SecretTickToken refuses a token limited to public or to some repositories, and the credentials others hold for the
// user (OAuth2 grants, authorized integrations): a tick releases key vault secrets to a job.
func SecretTickToken(ctx *context.APIContext) {
	if !utils.IsOrgWideToken(ctx) || !auth.IsHeldByUser(ctx.Authentication()) {
		ctx.Error(http.StatusForbidden, "SecretTickToken", "this credential can't change which jobs get key vault secrets")
	}
}

// ListSecretReferenceTicks lists the jobs that get the key vault secrets of a repository
func ListSecretReferenceTicks(ctx *context.APIContext) {
	// swagger:operation GET /repos/{owner}/{repo}/actions/secret_reference_ticks repository repoListSecretReferenceTicks
	// ---
	// summary: List the jobs that get secrets read from a key vault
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
	// responses:
	//   "200":
	//     "$ref": "#/responses/SecretReferenceTickList"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	ticks, err := secret_model.FindTicks(ctx, builder.Eq{"repo_id": ctx.Repo().Repository.ID})
	if err != nil {
		ctx.InternalServerError(err)
		return
	}
	res := make([]*api.SecretReferenceTick, len(ticks))
	for i, t := range ticks {
		res[i] = &api.SecretReferenceTick{Workflow: t.WorkflowPath, Job: t.JobID, SecretID: t.SecretID, TickedByID: t.TickedBy, Created: t.CreatedUnix.AsTime()}
	}
	ctx.JSON(http.StatusOK, res)
}

// TickSecretReference releases a key vault secret to a job
func TickSecretReference(ctx *context.APIContext) {
	// swagger:operation PUT /repos/{owner}/{repo}/actions/secret_reference_ticks repository repoTickSecretReference
	// ---
	// summary: Release a secret read from a key vault to a job of a workflow file on the default branch
	// description: >
	//   A repository admin ticks the repository's own secrets; a secret of its organization or project only an
	//   organization owner or a site admin.
	// consumes:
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
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/SecretReferenceTickOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	opt := web.GetForm(ctx).(*api.SecretReferenceTickOption)
	secretTicked(ctx, actions_service.TickReference(ctx, ctx.Doer(), ctx.Repo().Repository, opt.SecretID, opt.Workflow, opt.Job))
}

// UntickSecretReference stops releasing a key vault secret to a job
func UntickSecretReference(ctx *context.APIContext) {
	// swagger:operation DELETE /repos/{owner}/{repo}/actions/secret_reference_ticks repository repoUntickSecretReference
	// ---
	// summary: Stop releasing a secret read from a key vault to a job
	// consumes:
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
	// - name: body
	//   in: body
	//   schema:
	//     "$ref": "#/definitions/SecretReferenceTickOption"
	// responses:
	//   "204":
	//     "$ref": "#/responses/empty"
	//   "403":
	//     "$ref": "#/responses/forbidden"
	//   "404":
	//     "$ref": "#/responses/notFound"
	//   "422":
	//     "$ref": "#/responses/validationError"
	opt := web.GetForm(ctx).(*api.SecretReferenceTickOption)
	secretTicked(ctx, actions_service.UntickReference(ctx, ctx.Repo().Repository, opt.SecretID, opt.Workflow, opt.Job))
}

func secretTicked(ctx *context.APIContext, err error) {
	switch {
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound()
	case errors.Is(err, util.ErrPermissionDenied):
		ctx.Error(http.StatusForbidden, "", "only an organization owner or a site admin ticks a secret of the organization or the project")
	case err != nil:
		ctx.InternalServerError(err)
	default:
		ctx.Status(http.StatusNoContent)
	}
}
