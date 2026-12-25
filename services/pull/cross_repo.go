// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	"context"
	"errors"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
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

// AllowsPullBetween reports whether a pull request from head into base may be opened: always within a fork family;
// otherwise only between repositories of an organization that allows it ([repository.pull-request]
// ALLOW_CROSS_REPO_IN_ORG), or of two organizations that both allow it (ALLOW_CROSS_REPO_ACROSS_ORGS). Read
// permission on head is checked by the caller; whether the branches share history is checked when the pull request
// is created (ErrNoSharedHistory).
func AllowsPullBetween(ctx context.Context, head, base *repo_model.Repository) (bool, error) {
	if repo_model.IsForkFamily(head, base) {
		return true, nil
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
	return true, nil
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}
