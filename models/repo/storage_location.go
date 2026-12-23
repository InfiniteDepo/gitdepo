// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"
	"fmt"
	"path"
	"strings"

	"forgejo.org/models/db"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"

	"xorm.io/builder"
)

// LegacyStorageFolder returns the folder of a repository on the legacy share: <owner>/[<project>/]<name>.git.
func LegacyStorageFolder(ownerName, groupName, name string) string {
	return path.Join(strings.ToLower(ownerName), strings.ToLower(groupName), strings.ToLower(name)+".git")
}

// IsLegacyStorage reports whether the repository is on the legacy share, where its directories follow its names.
func (repo *Repository) IsLegacyStorage() bool {
	return repo.StorageShare == repostorage.LegacyShare
}

// FollowNames points the folder of a legacy repository at its current names; any other share keeps its folder.
// Call it whenever OwnerName, GroupID/GroupName or Name change, and write storage_folder with them.
func (repo *Repository) FollowNames() {
	if repo.IsLegacyStorage() {
		repo.StorageFolder = LegacyStorageFolder(repo.OwnerName, repo.groupSegment(), repo.Name)
	}
}

// SyncLegacyStorageFolders runs FollowNames for the legacy repositories matching cond, once their names changed in
// the database by a bulk update (owner or project rename).
func SyncLegacyStorageFolders(ctx context.Context, cond builder.Cond) error {
	var repos []*Repository
	if err := db.GetEngine(ctx).Where(builder.And(cond, builder.Eq{"storage_share": repostorage.LegacyShare})).
		Cols("id", "owner_name", "group_id", "group_name", "name", "storage_share", "storage_folder").Find(&repos); err != nil {
		return err
	}
	for _, repo := range repos {
		folder := repo.StorageFolder
		if repo.FollowNames(); repo.StorageFolder == folder {
			continue
		}
		if err := UpdateRepositoryCols(ctx, repo, "storage_folder"); err != nil {
			return err
		}
	}
	return nil
}

// ByIDShare returns the share of a repository in the by-id layout: its project's, its organization's for
// repositories outside projects, or its user's.
func ByIDShare(owner *user_model.User, groupID int64) string {
	switch {
	case groupID != 0:
		return fmt.Sprintf("p-%d", groupID)
	case owner.IsOrganization():
		return fmt.Sprintf("o-%d-direct", owner.ID)
	}
	return fmt.Sprintf("u-%d", owner.ID)
}

// AssignStorageLocation records where a new, just inserted repository's git data goes: by the configured layout,
// or at its names when legacy is set (an adopted repository, whose files are there already). It creates the share.
func AssignStorageLocation(ctx context.Context, owner *user_model.User, repo *Repository, legacy bool) error {
	if legacy || setting.RepoStorage.Layout == setting.RepoStorageLegacy {
		repo.StorageShare = repostorage.LegacyShare
		repo.FollowNames()
	} else {
		repo.StorageShare = ByIDShare(owner, repo.GroupID)
		repo.StorageFolder = fmt.Sprintf("%d.git", repo.ID)
		if err := repostorage.GetProvider().CreateShare(ctx, repo.StorageShare); err != nil {
			return fmt.Errorf("create share %s: %w", repo.StorageShare, err)
		}
	}
	return UpdateRepositoryCols(ctx, repo, "storage_share", "storage_folder")
}
