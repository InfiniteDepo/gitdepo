// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	audit_model "forgejo.org/models/audit"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/modules/base"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	"forgejo.org/services/context"
	"forgejo.org/services/externalsecret"
)

const (
	tplKeyVault  base.TplName = "admin/key_vault"
	keyVaultLink string       = "/admin/actions/key-vault"
)

type keyVaultGrant struct {
	*secret_model.ReferenceGrant
	Connection, Scope string
}

func renderKeyVault(ctx *context.Context, edit *secret_model.AzureConnection) {
	conns, err := secret_model.ListAzureConnections(ctx)
	if err != nil {
		ctx.ServerError("ListAzureConnections", err)
		return
	}
	grants, err := secret_model.ListGrants(ctx)
	if err != nil {
		ctx.ServerError("ListGrants", err)
		return
	}
	names := make(map[int64]string, len(conns))
	for _, c := range conns {
		names[c.ID] = c.Name
	}
	rows := make([]keyVaultGrant, 0, len(grants))
	for _, g := range grants {
		rows = append(rows, keyVaultGrant{g, names[g.ConnectionID], externalsecret.ScopeLabel(ctx, g)})
	}
	ctx.Data["Title"] = ctx.Tr("admin.key_vault")
	ctx.Data["PageIsAdminKeyVault"] = true
	ctx.Data["Connections"] = conns
	ctx.Data["Grants"] = rows
	ctx.Data["Edit"] = edit
	ctx.Data["Clouds"] = []string{"public", "usgov", "china"}
	ctx.Data["FederationIssuer"] = externalsecret.FederationIssuer()
	if edit != nil {
		ctx.Data["FederationSubject"] = externalsecret.FederationSubject(edit.ID)
		ctx.Data["FederationAudience"] = externalsecret.Clouds[edit.Cloud].Audience
		ctx.Data["EditVaults"] = strings.Join(edit.Vaults, "\n")
	}
	ctx.HTML(http.StatusOK, tplKeyVault)
}

// KeyVault lists the Azure connections and the grants, with the forms for new ones.
func KeyVault(ctx *context.Context) { renderKeyVault(ctx, nil) }

// EditKeyVaultConnection shows a connection's form.
func EditKeyVaultConnection(ctx *context.Context) {
	c, err := secret_model.GetAzureConnection(ctx, ctx.ParamsInt64("id"))
	if err != nil {
		keyVaultError(ctx, err)
		return
	}
	renderKeyVault(ctx, c)
}

// KeyVaultConnectionPost creates a connection or saves the one of the path. The client secret is write-only: an
// empty field keeps the stored one.
func KeyVaultConnectionPost(ctx *context.Context) {
	c := &secret_model.AzureConnection{}
	if id := ctx.ParamsInt64("id"); id != 0 {
		var err error
		if c, err = secret_model.GetAzureConnection(ctx, id); err != nil {
			keyVaultError(ctx, err)
			return
		}
	}
	c.Name = strings.TrimSpace(ctx.FormString("name"))
	c.Cloud = ctx.FormString("cloud")
	c.TenantID = strings.TrimSpace(ctx.FormString("tenant_id"))
	c.ClientID = strings.TrimSpace(ctx.FormString("client_id"))
	c.Vaults = strings.Fields(ctx.FormString("vaults"))
	if err := externalsecret.SaveConnection(ctx, c, ctx.FormString("client_secret"), ctx.FormString("auth") == "federation"); err != nil {
		keyVaultError(ctx, err)
		return
	}
	ctx.Flash.Success(ctx.Tr("admin.key_vault.saved"))
	ctx.Redirect(setting.AppSubURL + keyVaultLink + "/connections/" + strconv.FormatInt(c.ID, 10))
}

// KeyVaultConnectionDelete deletes a connection and its grants.
func KeyVaultConnectionDelete(ctx *context.Context) {
	if err := secret_model.DeleteAzureConnection(ctx, ctx.ParamsInt64("id")); err != nil {
		keyVaultError(ctx, err)
		return
	}
	ctx.Flash.Success(ctx.Tr("admin.key_vault.deleted"))
	ctx.Redirect(setting.AppSubURL + keyVaultLink)
}

// KeyVaultConnectionTest signs the connection in and checks that each of its vaults answers it; it shows reason
// codes only, never Azure's error text.
func KeyVaultConnectionTest(ctx *context.Context) {
	c, err := secret_model.GetAzureConnection(ctx, ctx.ParamsInt64("id"))
	if err != nil {
		keyVaultError(ctx, err)
		return
	}
	link := setting.AppSubURL + keyVaultLink + "/connections/" + strconv.FormatInt(c.ID, 10)
	result, err := externalsecret.TestConnection(ctx, c)
	class := ""
	if err != nil {
		class = externalsecret.Reason(err)
		ctx.Flash.Error(ctx.Tr("admin.key_vault.test_failed", ctx.Tr("admin.key_vault.reason."+class)))
	} else {
		var failed []string
		for vault, reason := range result {
			if reason != "" {
				failed = append(failed, vault+": "+ctx.Locale.TrString("admin.key_vault.reason."+reason))
				class = reason
			}
		}
		if len(failed) > 0 {
			ctx.Flash.Error(ctx.Tr("admin.key_vault.test_failed", strings.Join(failed, "; ")))
		} else {
			ctx.Flash.Success(ctx.Tr("admin.key_vault.test_ok"))
		}
	}
	result2 := audit_model.ResultSuccess
	if class != "" {
		result2 = audit_model.ResultFailure
	}
	audit_model.RecordActivity(ctx, audit_model.Event{
		Action: "activity.azure_connection.tested", Result: result2, TargetType: "azure_connection", TargetID: c.ID, TargetName: c.Name,
		Data: map[string]any{"class": class},
	})
	ctx.Redirect(link)
}

// KeyVaultGrantPost adds a grant.
func KeyVaultGrantPost(ctx *context.Context) {
	scope, err := externalsecret.ParseScope(ctx, ctx.FormString("scope"))
	if err != nil {
		keyVaultError(ctx, err)
		return
	}
	// "<connection ID> <vault>", one option per vault of a connection
	connID, vault, _ := strings.Cut(ctx.FormString("vault_choice"), " ")
	id, _ := strconv.ParseInt(connID, 10, 64)
	g := &secret_model.ReferenceGrant{
		ConnectionID: id, Vault: vault, SecretPattern: strings.TrimSpace(ctx.FormString("secret_pattern")),
		OwnerID: scope.OwnerID, GroupID: scope.GroupID, RepoID: scope.RepoID,
	}
	if err := secret_model.InsertGrant(ctx, g); err != nil {
		keyVaultError(ctx, err)
		return
	}
	ctx.Flash.Success(ctx.Tr("admin.key_vault.grant_saved"))
	ctx.Redirect(setting.AppSubURL + keyVaultLink)
}

// KeyVaultGrantDelete revokes a grant.
func KeyVaultGrantDelete(ctx *context.Context) {
	if err := secret_model.DeleteGrant(ctx, ctx.ParamsInt64("id")); err != nil {
		keyVaultError(ctx, err)
		return
	}
	ctx.Flash.Success(ctx.Tr("admin.key_vault.grant_deleted"))
	ctx.Redirect(setting.AppSubURL + keyVaultLink)
}

func keyVaultError(ctx *context.Context, err error) {
	switch {
	case errors.Is(err, externalsecret.ErrUnknownScope):
		ctx.Flash.Error(ctx.Tr("admin.key_vault.unknown_scope"))
	case errors.Is(err, util.ErrNotExist):
		ctx.NotFound("key vault", err)
		return
	case errors.Is(err, util.ErrInvalidArgument):
		ctx.Flash.Error(ctx.Tr("admin.key_vault.invalid"))
	case errors.Is(err, util.ErrPermissionDenied):
		log.Info("key vault change refused: %v", err)
		ctx.Error(http.StatusForbidden)
		return
	default:
		ctx.ServerError("key vault", err)
		return
	}
	ctx.Redirect(setting.AppSubURL + keyVaultLink)
}
