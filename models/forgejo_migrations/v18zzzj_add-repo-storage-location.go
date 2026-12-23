// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"path"
	"strconv"
	"strings"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add repository.storage_share and storage_folder, recording where every repository is now",
		Upgrade:     addRepoStorageLocation,
	})
}

type v18zzzjRepository struct {
	ID            int64
	OwnerName     string
	LowerName     string
	GroupID       int64
	GroupName     string
	StorageShare  string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	StorageFolder string `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
}

func (v18zzzjRepository) TableName() string {
	return "repository"
}

// addRepoStorageLocation records the place every repository has today, <owner>/[<project>/]<name>.git under the
// repository root (the legacy share ""), so nothing moves.
func addRepoStorageLocation(x *xorm.Engine) error {
	if _, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true}, new(v18zzzjRepository)); err != nil {
		return err
	}
	for lastID := int64(0); ; {
		var repos []*v18zzzjRepository
		if err := x.Where("id > ? AND storage_folder = ''", lastID).OrderBy("id").Limit(1000).Find(&repos); err != nil {
			return err
		}
		if len(repos) == 0 {
			return nil
		}
		for _, r := range repos {
			group := strings.ToLower(r.GroupName)
			if r.GroupID != 0 && group == "" {
				group = "@" + strconv.FormatInt(r.GroupID, 10)
			}
			r.StorageFolder = path.Join(strings.ToLower(r.OwnerName), group, r.LowerName+".git")
			if _, err := x.ID(r.ID).Cols("storage_folder").Update(r); err != nil {
				return err
			}
			lastID = r.ID
		}
	}
}
