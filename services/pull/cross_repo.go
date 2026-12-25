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

// ErrCrossRepoNotAllowed refuses a pull request from a repository outside the base's fork family that no setting
// allows; ErrCrossRepoExposes one that the settings allow but that would show the head's code to people who can't
// read it (crossRepoExposes).
var (
	ErrCrossRepoNotAllowed = errors.New("pull requests from this repository are not allowed: it is not a fork, and its organization doesn't allow pull requests between related repositories")
	ErrCrossRepoExposes    = errors.New("pull requests from this repository are not allowed: it is less visible than the base repository, which needs write access to its code, or its organization's private fork policy forbids it")
)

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

// AllowsPullBetween reports whether CheckPullBetween allows a pull request from head into base.
func AllowsPullBetween(ctx context.Context, head, base *repo_model.Repository, headPerm access_model.Permission) (bool, error) {
	err := CheckPullBetween(ctx, head, base, headPerm)
	if errors.Is(err, ErrCrossRepoNotAllowed) || errors.Is(err, ErrCrossRepoExposes) {
		return false, nil
	}
	return err == nil, err
}

// CheckPullBetween refuses a pull request from head into base opened by someone with headPerm on head
// (ErrCrossRepoNotAllowed, ErrCrossRepoExposes): it is always allowed within a fork family; otherwise only between
// repositories of an organization that allows it ([repository.pull-request] ALLOW_CROSS_REPO_IN_ORG), or of two
// organizations that both allow it (ALLOW_CROSS_REPO_ACROSS_ORGS), and never when it would carry code into a more
// visible base (crossRepoExposes). Read permission on head is checked by the caller; whether the branches share
// history is checked when the pull request is created (ErrNoSharedHistory).
func CheckPullBetween(ctx context.Context, head, base *repo_model.Repository, headPerm access_model.Permission) error {
	b, err := NewCrossRepoBase(ctx, base)
	if err != nil {
		return err
	}
	return b.Check(ctx, head, false, func() (access_model.Permission, error) { return headPerm, nil })
}

// CrossRepoBase runs CheckPullBetween for many heads into one base, reading the base's fork root, owner and
// setting once.
type CrossRepoBase struct {
	base    *repo_model.Repository
	root    int64
	allowed bool // the site and the base's organization allow pull requests from unrelated repositories
}

// NewCrossRepoBase prepares the checks of heads into base.
func NewCrossRepoBase(ctx context.Context, base *repo_model.Repository) (*CrossRepoBase, error) {
	root, err := repo_model.ForkRootID(ctx, base.ID)
	if err != nil {
		return nil, err
	}
	b := &CrossRepoBase{base: base, root: root}
	if !setting.Repository.PullRequest.AllowCrossRepoInOrg {
		return b, nil
	}
	if err := base.LoadOwner(ctx); err != nil || !base.Owner.IsOrganization() {
		return b, err
	}
	b.allowed, err = OrgAllowsCrossRepoPulls(ctx, base.OwnerID)
	return b, err
}

// Allowed reports whether the site and the base's organization allow pull requests from repositories outside the
// base's fork family at all.
func (b *CrossRepoBase) Allowed() bool {
	return b.allowed
}

// Check is CheckPullBetween for head. storedForkID says head.ForkID is as stored (a row just read from the
// database), so a head that is no fork is outside the base's family without a walk; headPerm is called only when
// the visibility rule needs it.
func (b *CrossRepoBase) Check(ctx context.Context, head *repo_model.Repository, storedForkID bool, headPerm func() (access_model.Permission, error)) error {
	headRoot := head.ID
	if !storedForkID || head.ForkID != 0 {
		var err error
		if headRoot, err = repo_model.ForkRootID(ctx, head.ID); err != nil {
			return err
		}
	}
	if headRoot == b.root {
		return nil
	}
	if !b.allowed || head.OwnerID != b.base.OwnerID && !setting.Repository.PullRequest.AllowCrossRepoAcrossOrgs {
		return ErrCrossRepoNotAllowed
	}
	if err := head.LoadOwner(ctx); err != nil {
		return err
	}
	if head.OwnerID != b.base.OwnerID {
		if !head.Owner.IsOrganization() {
			return ErrCrossRepoNotAllowed
		}
		if ok, err := OrgAllowsCrossRepoPulls(ctx, head.OwnerID); err != nil {
			return err
		} else if !ok {
			return ErrCrossRepoNotAllowed
		}
	}
	if exposes, err := crossRepoExposes(head, b.base, headPerm); err != nil {
		return err
	} else if exposes {
		return ErrCrossRepoExposes
	}
	return nil
}

// crossRepoExposes reports whether a pull request from head into base would show head's code to people who can't
// read head: a pull request needs only read access to its head, so the head organization's private fork policy
// applies to a private head, and a head less visible than base needs write access to head's code. Owners are loaded.
func crossRepoExposes(head, base *repo_model.Repository, headPerm func() (access_model.Permission, error)) (bool, error) {
	if visibilityRank(head) == 0 { // like a fork of a private repository
		switch repo_module.EffectivePrivateForkPolicy(head.Owner) {
		case user_model.PrivateForkAll:
		case user_model.PrivateForkOrg:
			if base.OwnerID != head.OwnerID {
				return true, nil
			}
		default:
			return true, nil
		}
	}
	if visibilityRank(head) >= visibilityRank(base) {
		return false, nil
	}
	perm, err := headPerm()
	return err == nil && !perm.CanWrite(unit_model.TypeCode), err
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
