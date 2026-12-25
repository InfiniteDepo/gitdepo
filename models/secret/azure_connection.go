// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package secret

import (
	"context"
	"slices"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/modules/util"
)

// ErrConnectionNotFound is a connection that is gone.
var (
	ErrConnectionNotFound  = util.NewNotExistErrorf("azure connection does not exist")
	ErrConnectionNameTaken = util.NewInvalidArgumentErrorf("an azure connection of that name exists")
)

// ListAzureConnections returns every connection by name.
func ListAzureConnections(ctx context.Context) ([]*AzureConnection, error) {
	var list []*AzureConnection
	return list, db.GetEngine(ctx).OrderBy("name").Find(&list)
}

// GetAzureConnection returns the connection with that ID.
func GetAzureConnection(ctx context.Context, id int64) (*AzureConnection, error) {
	c := new(AzureConnection)
	if has, err := db.GetEngine(ctx).ID(id).Get(c); err != nil {
		return nil, err
	} else if !has {
		return nil, ErrConnectionNotFound
	}
	return c, nil
}

func (c *AzureConnection) auditData() map[string]any {
	auth := "federation"
	if c.ClientSecret != "" {
		auth = "client_secret"
	}
	return map[string]any{"name": c.Name, "cloud": c.Cloud, "tenant_id": c.TenantID, "client_id": c.ClientID, "vaults": c.Vaults, "auth": auth}
}

func recordConnection(ctx context.Context, action string, c *AzureConnection, data map[string]any) error {
	return audit_model.Record(ctx, audit_model.Event{
		Action: action, Result: audit_model.ResultSuccess, TargetType: "azure_connection", TargetID: c.ID, TargetName: c.Name, Data: data,
	})
}

// SaveAzureConnection inserts c (ID 0) or updates it and records the change; secretChanged tells that the request set
// a new client secret (it is never compared or recorded). A grant of a vault the connection no longer lists stays, but
// allows nothing (the resolution checks the list).
func SaveAzureConnection(ctx context.Context, c *AzureConnection, secretChanged bool) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if taken, err := db.GetEngine(ctx).Where("name = ? AND id <> ?", c.Name, c.ID).Exist(new(AzureConnection)); err != nil {
			return err
		} else if taken {
			return ErrConnectionNameTaken
		}
		if c.ID == 0 {
			if err := db.Insert(ctx, c); err != nil {
				return err
			}
			return recordConnection(ctx, "admin.azure_connection.created", c, c.auditData())
		}
		stored, err := GetAzureConnection(ctx, c.ID)
		if err != nil {
			return err
		}
		if _, err := db.GetEngine(ctx).ID(c.ID).AllCols().Update(c); err != nil {
			return err
		}
		data := audit_model.Changes(stored.auditData(), c.auditData())
		if data == nil && !secretChanged {
			return nil
		}
		if data == nil {
			data = map[string]any{}
		}
		data["secret_changed"] = secretChanged
		return recordConnection(ctx, "admin.azure_connection.updated", c, data)
	})
}

// DeleteAzureConnection deletes the connection and its grants; references to it fail from then on.
func DeleteAzureConnection(ctx context.Context, id int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		c, err := GetAzureConnection(ctx, id)
		if err != nil {
			return err
		}
		n, err := db.GetEngine(ctx).Where("connection_id = ?", id).Delete(new(ReferenceGrant))
		if err != nil {
			return err
		}
		if _, err := db.DeleteByID[AzureConnection](ctx, id); err != nil {
			return err
		}
		return recordConnection(ctx, "admin.azure_connection.deleted", c, map[string]any{"name": c.Name, "counts": map[string]any{"grants": n}})
	})
}

// ListGrants returns every grant, by connection.
func ListGrants(ctx context.Context) ([]*ReferenceGrant, error) {
	var list []*ReferenceGrant
	return list, db.GetEngine(ctx).OrderBy("connection_id, id").Find(&list)
}

func (g *ReferenceGrant) auditData() map[string]any {
	return map[string]any{
		"connection_id": g.ConnectionID, "vault": g.Vault, "secret_pattern": g.SecretPattern,
		"owner_id": g.OwnerID, "group_id": g.GroupID, "repo_id": g.RepoID,
	}
}

// InsertGrant adds a grant of a vault of its connection, which must list the vault.
func InsertGrant(ctx context.Context, g *ReferenceGrant) error {
	if !ValidVaultSecretPattern(g.SecretPattern) || (g.OwnerID == 0 && g.RepoID == 0) || (g.RepoID != 0 && (g.OwnerID != 0 || g.GroupID != 0)) || (g.GroupID != 0 && g.OwnerID == 0) {
		return ErrInvalidReference
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		c, err := GetAzureConnection(ctx, g.ConnectionID)
		if err != nil {
			return err
		}
		if !slices.Contains(c.Vaults, g.Vault) {
			return ErrInvalidReference
		}
		if err := db.Insert(ctx, g); err != nil {
			return err
		}
		return audit_model.Record(ctx, audit_model.Event{
			Action: "admin.secret_reference_grant.created", Result: audit_model.ResultSuccess, TargetType: "secret_reference_grant", TargetID: g.ID, Data: g.auditData(),
		})
	})
}

// GetGrant returns the grant with that ID.
func GetGrant(ctx context.Context, id int64) (*ReferenceGrant, error) {
	g := new(ReferenceGrant)
	if has, err := db.GetEngine(ctx).ID(id).Get(g); err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("grant does not exist")
	}
	return g, nil
}

// DeleteGrant revokes a grant: the references it allowed fail when they are next resolved.
func DeleteGrant(ctx context.Context, id int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		g, err := GetGrant(ctx, id)
		if err != nil {
			return err
		}
		if _, err := db.DeleteByID[ReferenceGrant](ctx, id); err != nil {
			return err
		}
		return audit_model.Record(ctx, audit_model.Event{
			Action: "admin.secret_reference_grant.deleted", Result: audit_model.ResultSuccess, TargetType: "secret_reference_grant", TargetID: g.ID, Data: g.auditData(),
		})
	})
}
