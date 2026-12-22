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

// FollowDefaultBranch puts the default branch protection of repo on its current default branch, so a repository
// has at most one, always on its default branch. Call it only when the default branch changed. A rule whose branch
// doesn't exist (an empty repository, a first push to another branch, a migration) moves to the new default branch.
// Otherwise the old branch keeps its rule as an ordinary rule, which its admins may relax once the branch is no
// longer the default, and the new default branch gets the protection: its own rule becomes it, or a new one is made.
func FollowDefaultBranch(ctx context.Context, repo *repo_model.Repository) error {
	if repo.DefaultBranch == "" {
		return nil
	}
	var marked []*ProtectedBranch
	if err := db.GetEngine(ctx).Where(builder.Eq{"repo_id": repo.ID, "default_branch_protection": true}).OrderBy("id").Find(&marked); err != nil || len(marked) == 0 {
		return err
	}
	if len(marked) == 1 && marked[0].RuleName == repo.DefaultBranch {
		return nil
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		target, err := GetProtectedBranchRuleByName(ctx, repo.ID, repo.DefaultBranch)
		if err != nil {
			return err
		}
		var prev *ProtectedBranch // the protection the default branch had
		for _, pb := range marked {
			if pb.RuleName == repo.DefaultBranch {
				continue
			}
			if prev == nil {
				prev = pb
			}
			if target == nil {
				branch, err := GetBranch(ctx, repo.ID, pb.RuleName)
				if err != nil && !IsErrBranchNotExist(err) {
					return err
				}
				if err != nil || branch.IsDeleted {
					if err := updateDefaultRule(ctx, repo, pb, func() { pb.RuleName = repo.DefaultBranch }, "branch_name"); err != nil {
						return err
					}
					target = pb
					continue
				}
			}
			if err := updateDefaultRule(ctx, repo, pb, func() { pb.DefaultBranchProtection = false }, "default_branch_protection"); err != nil {
				return err
			}
		}
		if target == nil {
			return ProtectDefaultBranch(ctx, repo)
		}
		if target.DefaultBranchProtection || prev == nil {
			return nil
		}
		// the branch's own rule becomes the protection with the protection's settings, so a weaker rule prepared on
		// the branch can't relax it
		return updateDefaultRule(ctx, repo, target, func() {
			target.DefaultBranchProtection = true
			copyDefaultProtection(target, prev)
		})
	})
}

// copyDefaultProtection copies the settings ChangesDefaultProtection compares, except the name, from src to dst.
func copyDefaultProtection(dst, src *ProtectedBranch) {
	dst.CanPush, dst.EnableWhitelist, dst.WhitelistDeployKeys = src.CanPush, src.EnableWhitelist, src.WhitelistDeployKeys
	dst.UnprotectedFilePatterns = src.UnprotectedFilePatterns
	dst.WhitelistUserIDs, dst.WhitelistTeamIDs = slices.Clone(src.WhitelistUserIDs), slices.Clone(src.WhitelistTeamIDs)
	dst.WhitelistDeployKeyIDs = slices.Clone(src.WhitelistDeployKeyIDs)
	dst.DeleteAllowlistUserIDs, dst.DeleteAllowlistTeamIDs = slices.Clone(src.DeleteAllowlistUserIDs), slices.Clone(src.DeleteAllowlistTeamIDs)
	dst.DeleteAllowlistDeployKeyIDs = slices.Clone(src.DeleteAllowlistDeployKeyIDs)
	dst.ForcePushAllowlistUserIDs, dst.ForcePushAllowlistTeamIDs = slices.Clone(src.ForcePushAllowlistUserIDs), slices.Clone(src.ForcePushAllowlistTeamIDs)
	dst.ForcePushAllowlistDeployKeyIDs = slices.Clone(src.ForcePushAllowlistDeployKeyIDs)
}

// updateDefaultRule changes the columns of pb that change sets (every column without cols) and records the change.
func updateDefaultRule(ctx context.Context, repo *repo_model.Repository, pb *ProtectedBranch, change func(), cols ...string) error {
	before, err := storedBranchRule(ctx, pb.ID)
	if err != nil {
		return err
	}
	change()
	sess := db.GetEngine(ctx).ID(pb.ID)
	if len(cols) == 0 {
		sess = sess.AllCols()
	} else {
		sess = sess.Cols(cols...)
	}
	if _, err := sess.Update(pb); err != nil {
		return err
	}
	return recordBranchRule(ctx, repo, pb, before)
}

// ChangesDefaultProtection reports whether the saved rule pb changes the settings of the default branch protection
// old: the branch it protects, who may push, delete or force-push, and the files a push may change without that.
func ChangesDefaultProtection(old, pb *ProtectedBranch) bool {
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
