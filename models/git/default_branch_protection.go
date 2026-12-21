// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"cmp"
	"context"
	"slices"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// OrgDefaultBranchProtectionKey is the user setting with which an organization overrides the site's default branch
// protection: setting.DefaultBranchProtectionOn or Off; no row means the site setting.
const OrgDefaultBranchProtectionKey = "repository.default_branch_protection"

// ErrRelaxDefaultBranchProtection refuses a change of the push, delete or force-push settings of a default branch
// protection (or its deletion) by someone who may not relax it.
var ErrRelaxDefaultBranchProtection = util.NewPermissionDeniedErrorf("only a site administrator, or an organization owner where the site allows it, can relax the default branch protection")

// DefaultBranchProtectionEnabled reports whether a new repository of owner gets its default branch protected: the
// organization's own setting, else the site's.
func DefaultBranchProtectionEnabled(ctx context.Context, owner *user_model.User) (bool, error) {
	if owner.IsOrganization() {
		v, err := user_model.GetUserSetting(ctx, owner.ID, OrgDefaultBranchProtectionKey)
		if err != nil {
			return false, err
		}
		switch v {
		case setting.DefaultBranchProtectionOn:
			return true, nil
		case setting.DefaultBranchProtectionOff:
			return false, nil
		}
	}
	return setting.Config().DefaultBranchProtection.Value(ctx).Enabled(), nil
}

// MayRelaxDefaultBranchProtection reports whether doer may change the push, delete and force-push settings of the
// default branch protection of repo, or delete it: site admins, and the acting owners of the organization that owns
// repo when the site lets organization owners relax it.
func MayRelaxDefaultBranchProtection(ctx context.Context, doer *user_model.User, repo *repo_model.Repository) (bool, error) {
	if doer == nil {
		return false, nil
	}
	if doer.IsAdmin {
		return true, nil
	}
	if err := repo.LoadOwner(ctx); err != nil {
		return false, err
	}
	if !repo.Owner.IsOrganization() || !setting.Config().DefaultBranchProtection.Value(ctx).OrgOwnersCanRelax {
		return false, nil
	}
	return organization.OrgFromUser(repo.Owner).IsActingOwner(ctx, doer)
}

// ProtectDefaultBranch gives the default branch of a new repository the default branch protection: no direct push
// (changes only through pull requests), no force push, no deletion.
func ProtectDefaultBranch(ctx context.Context, repo *repo_model.Repository) error {
	return UpdateProtectBranch(ctx, repo, &ProtectedBranch{
		RepoID:                  repo.ID,
		RuleName:                cmp.Or(repo.DefaultBranch, setting.Repository.DefaultBranch),
		DefaultBranchProtection: true,
	}, WhitelistOptions{})
}

// FollowDefaultBranch gives the current default branch of repo the default branch protection when the repository
// has one and no rule of that name exists. A default branch protection whose branch doesn't exist (an empty
// repository, a first push to another branch, a migration) moves there; one whose branch exists stays where it is,
// still marked, and the new default branch gets a new one. So moving the default branch away and back never leaves
// the old branch unprotected.
func FollowDefaultBranch(ctx context.Context, repo *repo_model.Repository) error {
	if repo.DefaultBranch == "" {
		return nil
	}
	if other, err := GetProtectedBranchRuleByName(ctx, repo.ID, repo.DefaultBranch); err != nil || other != nil {
		return err
	}
	var marked []*ProtectedBranch
	if err := db.GetEngine(ctx).Where(builder.Eq{"repo_id": repo.ID, "default_branch_protection": true}).OrderBy("id").Find(&marked); err != nil || len(marked) == 0 {
		return err
	}
	for _, pb := range marked {
		branch, err := GetBranch(ctx, repo.ID, pb.RuleName)
		if err != nil && !IsErrBranchNotExist(err) {
			return err
		}
		if err == nil && !branch.IsDeleted {
			continue
		}
		return db.WithTx(ctx, func(ctx context.Context) error {
			before, err := storedBranchRule(ctx, pb.ID)
			if err != nil {
				return err
			}
			pb.RuleName = repo.DefaultBranch
			if _, err := db.GetEngine(ctx).ID(pb.ID).Cols("branch_name").Update(pb); err != nil {
				return err
			}
			return recordBranchRule(ctx, repo, pb, before)
		})
	}
	return ProtectDefaultBranch(ctx, repo)
}

// changesDefaultProtection reports whether the saved rule pb changes the settings of the default branch protection
// old: the branch it protects, who may push, delete or force-push, and the files a push may change without that.
func changesDefaultProtection(old, pb *ProtectedBranch) bool {
	return old.RuleName != pb.RuleName || old.CanPush != pb.CanPush || old.UnprotectedFilePatterns != pb.UnprotectedFilePatterns || old.EnableWhitelist != pb.EnableWhitelist ||
		old.WhitelistDeployKeys != pb.WhitelistDeployKeys ||
		!slices.Equal(old.WhitelistUserIDs, pb.WhitelistUserIDs) || !slices.Equal(old.WhitelistTeamIDs, pb.WhitelistTeamIDs) ||
		!slices.Equal(old.WhitelistDeployKeyIDs, pb.WhitelistDeployKeyIDs) ||
		!slices.Equal(old.DeleteAllowlistUserIDs, pb.DeleteAllowlistUserIDs) ||
		!slices.Equal(old.DeleteAllowlistTeamIDs, pb.DeleteAllowlistTeamIDs) ||
		!slices.Equal(old.DeleteAllowlistDeployKeyIDs, pb.DeleteAllowlistDeployKeyIDs) ||
		!slices.Equal(old.ForcePushAllowlistUserIDs, pb.ForcePushAllowlistUserIDs) ||
		!slices.Equal(old.ForcePushAllowlistTeamIDs, pb.ForcePushAllowlistTeamIDs) ||
		!slices.Equal(old.ForcePushAllowlistDeployKeyIDs, pb.ForcePushAllowlistDeployKeyIDs)
}

// GetOrgDefaultBranchProtection returns the organization's own setting: setting.DefaultBranchProtectionOn or Off, or
// "" for the site setting.
func GetOrgDefaultBranchProtection(ctx context.Context, orgID int64) (string, error) {
	return user_model.GetUserSetting(ctx, orgID, OrgDefaultBranchProtectionKey)
}

// SetOrgDefaultBranchProtection stores the organization's own setting (mode "" goes back to the site setting) and
// records a change in the audit log. A change that leaves new repositories unprotected needs a site admin as doer
// unless the site lets organization owners relax the protection; a nil doer is a system change.
func SetOrgDefaultBranchProtection(ctx context.Context, doer, org *user_model.User, mode string) error {
	switch mode {
	case "", setting.DefaultBranchProtectionOn, setting.DefaultBranchProtectionOff:
	default:
		return util.NewInvalidArgumentErrorf("unknown default branch protection %q", mode)
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		old, err := GetOrgDefaultBranchProtection(ctx, org.ID)
		if err != nil || old == mode {
			return err
		}
		site := setting.Config().DefaultBranchProtection.Value(ctx)
		if doer != nil && !doer.IsAdmin && !site.OrgOwnersCanRelax &&
			(mode == setting.DefaultBranchProtectionOff || mode == "" && !site.Enabled()) {
			return ErrRelaxDefaultBranchProtection
		}
		if mode == "" {
			err = user_model.DeleteUserSetting(ctx, org.ID, OrgDefaultBranchProtectionKey)
		} else {
			err = user_model.SetUserSetting(ctx, org.ID, OrgDefaultBranchProtectionKey, mode)
		}
		if err != nil {
			return err
		}
		return user_model.RecordOrg(ctx, "org.default_branch_protection.changed", org,
			audit_model.Changes(map[string]any{"mode": cmp.Or(old, "site")}, map[string]any{"mode": cmp.Or(mode, "site")}))
	})
}
