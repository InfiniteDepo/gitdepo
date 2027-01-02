// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"
	"errors"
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

// StorageLocation returns the share and folder of the repository's git data (gitrepo.SetDefaultBranch).
func (repo *Repository) StorageLocation() (share, folder string) {
	return repo.StorageShare, repo.StorageFolder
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

// ByIDShare returns the share of a repository in the by-id layout: its project's (group, nil outside projects), its
// organization's for repositories outside projects, or its user's.
func ByIDShare(owner *user_model.User, group *RepoGroup) string {
	switch {
	case group != nil:
		return group.StorageShare()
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
		var group *RepoGroup
		if repo.GroupID != 0 {
			var err error
			if group, err = GetRepoGroupByID(ctx, owner.ID, repo.GroupID); err != nil {
				return err
			}
		}
		repo.StorageShare = ByIDShare(owner, group)
		repo.StorageFolder = fmt.Sprintf("%d.git", repo.ID)
		if err := repostorage.GetProvider().CreateShare(ctx, repo.StorageShare); err != nil {
			return fmt.Errorf("create share %s: %w", repo.StorageShare, err)
		}
	}
	return UpdateRepositoryCols(ctx, repo, "storage_share", "storage_folder")
}

// SwitchingStorageMessage is what a change of git data answers when it waited too long for its repository's storage
// switch: web pages, the API (503 with Retry-After) and git's own output.
const SwitchingStorageMessage = "This repository is switching storage, try again in a moment"

// SwitchingStorageRetryAfter is the Retry-After, in seconds, of a refusal with SwitchingStorageMessage.
const SwitchingStorageRetryAfter = 10

// MoveFailedMessage is the error of a failed move shown to anyone but a site admin: the error itself can hold paths.
const MoveFailedMessage = "The move failed. A site administrator can see why."

// MoveRunningMessage is what git shows after a push while the repository's storage move runs.
const MoveRunningMessage = "This repository is moving to another storage location. A push or merge may pause for a few seconds while it switches over."

// ReadOnlyMoveMessage is what a change of git data answers while its repository is read-only during a move.
const ReadOnlyMoveMessage = "This repository is read-only while it moves to another storage location, try again once the move has finished"

// ReadOnlyMoveRetryAfter is the Retry-After, in seconds, of a refusal with ReadOnlyMoveMessage.
const ReadOnlyMoveRetryAfter = 60

// ErrSwitchingStorage refuses a change of git data that waited too long for its repository's storage switch, or that
// came while the repository is read-only during a move (ReadOnly).
type ErrSwitchingStorage struct {
	RepoID   int64
	ReadOnly bool
}

func (err ErrSwitchingStorage) Error() string {
	if err.ReadOnly {
		return ReadOnlyMoveMessage
	}
	return SwitchingStorageMessage
}

// RetryAfter is the Retry-After, in seconds, of the refusal.
func (err ErrSwitchingStorage) RetryAfter() int {
	if err.ReadOnly {
		return ReadOnlyMoveRetryAfter
	}
	return SwitchingStorageRetryAfter
}

// IsErrSwitchingStorage reports whether err is or wraps an ErrSwitchingStorage.
func IsErrSwitchingStorage(err error) bool {
	return errors.As(err, &ErrSwitchingStorage{})
}

// GetStorageLocation reads the stored location of a repository, for code that waited for a switch with a repository
// loaded before it.
func GetStorageLocation(ctx context.Context, repoID int64) (share, folder string, err error) {
	var loc struct {
		StorageShare  string
		StorageFolder string
	}
	has, err := db.GetEngine(ctx).Table("repository").Cols("storage_share", "storage_folder").Where("id = ?", repoID).Get(&loc)
	if err != nil {
		return "", "", err
	}
	if !has {
		return "", "", ErrRepoNotExist{ID: repoID}
	}
	return loc.StorageShare, loc.StorageFolder, nil
}
