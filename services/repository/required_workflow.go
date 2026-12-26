// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repository

import (
	"context"
	"errors"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
)

// checkRequiredWorkflowRename refuses a rename by doer of repo (newName) or of its branch (from, to) that would stop a
// required workflow of the organization from applying: a repository admin could leave the policy that way. Organization
// owners and site admins, who may change the required workflows anyway, may.
func checkRequiredWorkflowRename(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, newName, from, to string) error {
	err := actions_model.CheckRequiredWorkflowRename(ctx, repo, newName, from, to)
	if !errors.As(err, new(actions_model.ErrRequiredWorkflowRename)) {
		return err
	}
	if doer.IsAdmin {
		return nil
	}
	if owner, oerr := organization.GetOrgByID(ctx, repo.OwnerID); oerr != nil {
		return oerr
	} else if ok, oerr := owner.IsActingOwner(ctx, doer); oerr != nil || ok {
		return oerr
	}
	return err
}
