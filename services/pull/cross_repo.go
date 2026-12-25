// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	"context"
	"errors"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	unit_model "forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/structs"
)

// OrgAllowCrossRepoPullsKey is the user setting with which an organization allows pull requests between its
// repositories that are not forks of each other (#55): "true"; no row means off.
const OrgAllowCrossRepoPullsKey = "repository.cross_repo_pull_requests"

// ErrNoSharedHistory refuses a pull request between two repositories whose head and base branches have no common
// ancestor.
var ErrNoSharedHistory = errors.New("these repositories share no history")

// OrgAllowsCrossRepoPulls reports whether the organization's own setting allows pull requests between its unrelated
// repositories (the site may still forbid them, see AllowsPullBetween).
func OrgAllowsCrossRepoPulls(ctx context.Context, orgID int64) (bool, error) {
	v, err := user_model.GetUserSetting(ctx, orgID, OrgAllowCrossRepoPullsKey)
	return v == "true", err
}

// SetOrgAllowCrossRepoPulls stores the organization's setting and records a change in the audit log.
func SetOrgAllowCrossRepoPulls(ctx context.Context, org *user_model.User, allow bool) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		old, err := OrgAllowsCrossRepoPulls(ctx, org.ID)
		if err != nil || old == allow {
			return err
		}
		if allow {
			err = user_model.SetUserSetting(ctx, org.ID, OrgAllowCrossRepoPullsKey, "true")
		} else {
			err = user_model.DeleteUserSetting(ctx, org.ID, OrgAllowCrossRepoPullsKey)
		}
		if err != nil {
			return err
		}
		return user_model.RecordOrg(ctx, "org.cross_repo_pulls.changed", org,
			audit_model.Changes(map[string]any{"mode": onOff(old)}, map[string]any{"mode": onOff(allow)}))
	})
}

// AllowsPullBetween reports whether a pull request from head into base may be opened by someone with headPerm on
// head: always within a fork family; otherwise only between repositories of an organization that allows it
// ([repository.pull-request] ALLOW_CROSS_REPO_IN_ORG), or of two organizations that both allow it
// (ALLOW_CROSS_REPO_ACROSS_ORGS), and never when it would carry code into a more visible base (crossRepoExposes).
// Read permission on head is checked by the caller; whether the branches share history is checked when the pull
// request is created (ErrNoSharedHistory).
func AllowsPullBetween(ctx context.Context, head, base *repo_model.Repository, headPerm access_model.Permission) (bool, error) {
	if family, err := repo_model.IsForkFamily(ctx, head, base); err != nil || family {
		return family, err
	}
	cfg := setting.Repository.PullRequest
	if !cfg.AllowCrossRepoInOrg || head.OwnerID != base.OwnerID && !cfg.AllowCrossRepoAcrossOrgs {
		return false, nil
	}
	for _, repo := range []*repo_model.Repository{base, head} {
		if err := repo.LoadOwner(ctx); err != nil {
			return false, err
		}
		if !repo.Owner.IsOrganization() {
			return false, nil
		}
		if ok, err := OrgAllowsCrossRepoPulls(ctx, repo.OwnerID); err != nil || !ok {
			return false, err
		}
	}
	return !crossRepoExposes(head, base, headPerm), nil
}

// crossRepoExposes reports whether a pull request from head into base would show head's code to people who can't
// read head: a pull request needs only read access to its head, so the head organization's private fork policy
// applies to a private head, and a head less visible than base needs write access to head's code. Owners are loaded.
func crossRepoExposes(head, base *repo_model.Repository, headPerm access_model.Permission) bool {
	if visibilityRank(head) == 0 { // like a fork of a private repository
		switch repo_module.EffectivePrivateForkPolicy(head.Owner) {
		case user_model.PrivateForkAll:
		case user_model.PrivateForkOrg:
			if base.OwnerID != head.OwnerID {
				return true
			}
		default:
			return true
		}
	}
	return visibilityRank(head) < visibilityRank(base) && !headPerm.CanWrite(unit_model.TypeCode)
}

// visibilityRank orders who can read a repository: 0 private (repository or owner), 1 a limited owner, 2 public.
func visibilityRank(repo *repo_model.Repository) int {
	switch {
	case repo.IsPrivate || repo.Owner.Visibility == structs.VisibleTypePrivate:
		return 0
	case repo.Owner.Visibility == structs.VisibleTypeLimited:
		return 1
	}
	return 2
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}
