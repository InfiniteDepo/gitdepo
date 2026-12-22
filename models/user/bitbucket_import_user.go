// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package user

import (
	"context"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"
)

// BitbucketImportUser records that a Bitbucket import (--import-users) created the user of a Bitbucket user. Only such
// users are reused as created by an import and get their Bitbucket SSH keys on later runs. The row is removed with
// the user.
type BitbucketImportUser struct {
	ID          int64              `xorm:"pk autoincr"`
	Server      string             `xorm:"UNIQUE(s) NOT NULL"` // base URL of the Bitbucket server
	BitbucketID int64              `xorm:"UNIQUE(s) NOT NULL"` // the Bitbucket user's ID
	Slug        string             `xorm:"NOT NULL DEFAULT ''"`
	UserID      int64              `xorm:"INDEX NOT NULL"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
}

func init() {
	db.RegisterModel(new(BitbucketImportUser))
}

// GetBitbucketImportedUser returns the user an import created for the Bitbucket user, or ErrUserNotExist if there is
// none (a row whose user is gone counts for nothing).
func GetBitbucketImportedUser(ctx context.Context, server string, bitbucketID int64) (*User, error) {
	row := new(BitbucketImportUser)
	if bitbucketID <= 0 {
		return nil, ErrUserNotExist{}
	} else if has, err := db.GetEngine(ctx).Where("server = ? AND bitbucket_id = ?", server, bitbucketID).Get(row); err != nil {
		return nil, err
	} else if !has {
		return nil, ErrUserNotExist{}
	}
	return GetUserByID(ctx, row.UserID)
}
