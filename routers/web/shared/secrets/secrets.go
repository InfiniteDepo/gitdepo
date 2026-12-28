// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package secrets

import (
	"errors"
	"net/http"
	"strings"

	"forgejo.org/models/db"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/modules/log"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	actions_service "forgejo.org/services/actions"
	"forgejo.org/services/context"
	"forgejo.org/services/forms"
	secrets_service "forgejo.org/services/secrets"
)

// SetSecretsContext lists the secrets of a level: an owner, a project of an owner, a repository, or (environmentID not
// 0) an environment of the repository. The handlers below take the same level.
func SetSecretsContext(ctx *context.Context, ownerID, groupID, repoID, environmentID int64) {
	secrets, err := db.Find[secret_model.Secret](ctx, secret_model.FindSecretsOptions{OwnerID: ownerID, GroupID: groupID, RepoID: repoID, EnvironmentID: environmentID})
	if err != nil {
		ctx.ServerError("FindSecrets", err)
		return
	}

	ctx.Data["Secrets"] = secrets

	// the Key Vault secrets this level may refer to
	scope, err := secret_model.ScopeOf(ctx, &secret_model.Secret{OwnerID: ownerID, GroupID: groupID, RepoID: repoID})
	if err != nil {
		ctx.ServerError("ScopeOf", err)
		return
	}
	grants, err := secret_model.FindGrantsCovering(ctx, scope)
	if err != nil {
		ctx.ServerError("FindGrantsCovering", err)
		return
	}
	ctx.Data["SecretGrants"] = grants

	// which jobs get the references: the repository's table, or for an organization or project who ticked its own
	switch {
	case environmentID != 0:
	case repoID != 0:
		if ctx.Data["TickTable"], err = actions_service.LoadTickTable(ctx, ctx.Doer, ctx.Repo.Repository); err != nil {
			ctx.ServerError("LoadTickTable", err)
		}
	default:
		if ctx.Data["LevelTicks"], err = actions_service.FindLevelTicks(ctx, ownerID, groupID); err != nil {
			ctx.ServerError("FindLevelTicks", err)
		}
	}
}

// TickPost ticks (form value "on") or unticks a cell of the repository's Key Vault access table: the secret reference
// "secret_id" for the job "job" of the workflow file "workflow".
func TickPost(ctx *context.Context, redirectURL string) {
	var err error
	if ctx.FormBool("on") {
		err = actions_service.TickReference(ctx, ctx.Doer, ctx.Repo.Repository, ctx.FormInt64("secret_id"), ctx.FormString("workflow"), ctx.FormString("job"))
	} else {
		err = actions_service.UntickReference(ctx, ctx.Repo.Repository, ctx.FormInt64("secret_id"), ctx.FormString("workflow"), ctx.FormString("job"))
	}
	ticked(ctx, err, redirectURL)
}

// UntickPost takes the tick "tick_id" of a reference of the organization (groupID 0) or the project away.
func UntickPost(ctx *context.Context, ownerID, groupID int64, redirectURL string) {
	ticked(ctx, actions_service.UntickLevelTick(ctx, ownerID, groupID, ctx.FormInt64("tick_id")), redirectURL)
}

func ticked(ctx *context.Context, err error, redirectURL string) {
	switch {
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound("tick", err)
	case errors.Is(err, util.ErrPermissionDenied):
		ctx.Error(http.StatusForbidden)
	case err != nil:
		ctx.ServerError("tick", err)
	default:
		ctx.Flash.Success(ctx.Tr("actions.secrets.ticks.saved"))
		ctx.Redirect(redirectURL)
	}
}

func CreateSecretPost(ctx *context.Context, ownerID, groupID, repoID, environmentID int64, redirectURL string) {
	form := web.GetForm(ctx).(*forms.CreateSecretForm)

	var secret *secret_model.Secret
	var err error
	switch {
	case form.GrantID != 0:
		secret, err = secrets_service.CreateSecretReference(ctx, ownerID, groupID, repoID, environmentID, form.Name, form.GrantID, strings.TrimSpace(form.RefName), strings.TrimSpace(form.RefVersion), form.RefType)
	case form.Data == "":
		ctx.JSONError(ctx.Tr("actions.secrets.creation.value_required"))
		return
	default:
		secret, err = secrets_service.CreateSecret(ctx, ownerID, groupID, repoID, environmentID, form.Name, form.Data)
	}
	if err != nil {
		Failed(ctx, "CreateSecret", err, ctx.Tr("secrets.creation.failed"), ctx.Tr("actions.secrets.value_too_large", secret_model.MaxValueSize>>10))
		return
	}

	ctx.Flash.Success(ctx.Tr("secrets.creation.success", secret.Name))
	ctx.JSONRedirect(redirectURL)
}

func EditSecretPost(ctx *context.Context, ownerID, groupID, repoID, environmentID, id int64, redirectURL string) {
	form := web.GetForm(ctx).(*forms.EditSecretForm)

	secret, err := secrets_service.EditSecret(ctx, ownerID, groupID, repoID, environmentID, id, form.Name, form.Data)
	if err != nil {
		Failed(ctx, "EditSecret", err, ctx.Tr("actions.secrets.mutation.failure_message", form.Name), ctx.Tr("actions.secrets.value_too_large", secret_model.MaxValueSize>>10))
		return
	}

	ctx.Flash.Success(ctx.Tr("actions.secrets.mutation.success_message", secret.Name))
	ctx.JSONRedirect(redirectURL)
}

func DeleteSecretPost(ctx *context.Context, ownerID, groupID, repoID, environmentID, id int64, redirectURL string) {
	err := secrets_service.DeleteSecretByID(ctx, ownerID, groupID, repoID, environmentID, id)
	if err != nil {
		Failed(ctx, "DeleteSecretByID", err, ctx.Tr("secrets.deletion.failed"), nil)
		return
	}

	ctx.Flash.Success(ctx.Tr("secrets.deletion.success"))
	ctx.JSONRedirect(redirectURL)
}

// Failed answers a change of a secret or variable that didn't happen: 404 for one that is not of the level (one answer
// for edit and delete), 403 for a change that is not the doer's own act (a refusal, logged at Info), tooLarge for a
// value over secret_model.MaxValueSize, otherwise msg, with the error logged.
func Failed(ctx *context.Context, what string, err error, msg, tooLarge any) {
	switch {
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound(what, err)
	case errors.Is(err, secret_model.ErrNoGrant):
		ctx.JSONError(ctx.Tr("actions.secrets.reference.no_grant"))
	case errors.Is(err, secret_model.ErrInvalidReference):
		ctx.JSONError(ctx.Tr("actions.secrets.reference.invalid"))
	case errors.Is(err, util.ErrPermissionDenied):
		log.Info("%s refused: %v", what, err)
		ctx.Error(http.StatusForbidden)
	case errors.Is(err, secret_model.ErrValueTooLarge):
		ctx.JSONError(tooLarge)
	case errors.Is(err, secret_model.ErrEnvironmentFull):
		ctx.JSONError(ctx.Tr("actions.environments.full", secret_model.MaxPerEnvironment, secret_model.MaxPerEnvironment))
	default:
		log.Error("%s failed: %v", what, err)
		ctx.JSONError(msg)
	}
}
