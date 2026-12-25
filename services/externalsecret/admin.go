// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package externalsecret

import (
	"context"
	"errors"
	"strconv"
	"strings"

	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/secret"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
)

// ErrUnknownScope is a grant scope that names no organization, user, project or repository.
var ErrUnknownScope = util.NewInvalidArgumentErrorf("unknown scope")

// SaveConnection validates and saves c; clientSecret, if not empty, replaces the stored one (encrypted), and
// useFederation drops it, so the connection signs in by workload identity federation.
func SaveConnection(ctx context.Context, c *secret_model.AzureConnection, clientSecret string, useFederation bool) error {
	if err := ValidateConnection(c); err != nil {
		return err
	}
	changed := false
	switch {
	case clientSecret != "":
		enc, err := secret.EncryptSecret(setting.SecretKey, clientSecret)
		if err != nil {
			return err
		}
		c.ClientSecret, changed = enc, true
	case useFederation:
		changed = c.ClientSecret != ""
		c.ClientSecret = ""
	}
	return secret_model.SaveAzureConnection(ctx, c, changed)
}

// ParseScope reads a grant scope: "owner", "owner/project", "owner/repo" or "owner/project/repo".
func ParseScope(ctx context.Context, text string) (secret_model.Scope, error) {
	parts := strings.Split(strings.Trim(strings.TrimSpace(text), "/"), "/")
	owner, err := user_model.GetUserByName(ctx, parts[0])
	if err != nil {
		return secret_model.Scope{}, unknownScope(err)
	}
	switch len(parts) {
	case 1:
		return secret_model.Scope{OwnerID: owner.ID}, nil
	case 2:
		// a project and a root repository never share a name
		if repo, err := repo_model.GetRepositoryByName(ctx, owner.ID, parts[1]); err == nil {
			return secret_model.Scope{OwnerID: repo.OwnerID, RepoID: repo.ID}, nil
		} else if !errors.Is(err, util.ErrNotExist) {
			return secret_model.Scope{}, err
		}
		g, err := repo_model.GetRepoGroupByName(ctx, owner.ID, parts[1])
		if err != nil {
			return secret_model.Scope{}, unknownScope(err)
		}
		return secret_model.Scope{OwnerID: owner.ID, GroupID: g.ID}, nil
	case 3:
		repo, err := repo_model.GetRepositoryByRef(ctx, owner.Name, parts[1], parts[2])
		if err != nil {
			return secret_model.Scope{}, unknownScope(err)
		}
		return secret_model.Scope{OwnerID: repo.OwnerID, GroupID: repo.GroupID, RepoID: repo.ID}, nil
	}
	return secret_model.Scope{}, ErrUnknownScope
}

func unknownScope(err error) error {
	if errors.Is(err, util.ErrNotExist) {
		return ErrUnknownScope
	}
	return err
}

// ScopeLabel names the scope of g as ParseScope reads it, or "#<id>" for one that is gone.
func ScopeLabel(ctx context.Context, g *secret_model.ReferenceGrant) string {
	if g.RepoID != 0 {
		if repo, err := repo_model.GetRepositoryByID(ctx, g.RepoID); err == nil {
			return repo.FullName()
		}
		return "#repo-" + strconv.FormatInt(g.RepoID, 10)
	}
	owner, err := user_model.GetUserByID(ctx, g.OwnerID)
	if err != nil {
		return "#owner-" + strconv.FormatInt(g.OwnerID, 10)
	}
	if g.GroupID == 0 {
		return owner.Name
	}
	if group, err := repo_model.GetRepoGroupByID(ctx, g.OwnerID, g.GroupID); err == nil {
		return owner.Name + "/" + group.Name
	}
	return owner.Name + "/#project-" + strconv.FormatInt(g.GroupID, 10)
}
