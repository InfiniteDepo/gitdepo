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
	ID          int64  `xorm:"pk autoincr"`
	Server      string `xorm:"UNIQUE(s) NOT NULL"` // base URL of the Bitbucket server
	BitbucketID int64  `xorm:"UNIQUE(s) NOT NULL"` // the Bitbucket user's ID
	Slug        string `xorm:"NOT NULL DEFAULT ''"`
	UserID      int64  `xorm:"INDEX NOT NULL"`
	// Merged: an admin merged the placeholder into UserID, an account of its own: later imports change nothing of it
	Merged      bool               `xorm:"NOT NULL DEFAULT false"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
}

func init() {
	db.RegisterModel(new(BitbucketImportUser))
}

// GetBitbucketImportedUser returns the user an import created for the Bitbucket user, or the account an admin merged
// its placeholder into (merged), or ErrUserNotExist if there is none.
func GetBitbucketImportedUser(ctx context.Context, server string, bitbucketID int64) (u *User, merged bool, err error) {
	row := new(BitbucketImportUser)
	if bitbucketID <= 0 {
		return nil, false, ErrUserNotExist{}
	} else if has, err := db.GetEngine(ctx).Where("server = ? AND bitbucket_id = ?", server, bitbucketID).Get(row); err != nil {
		return nil, false, err
	} else if !has {
		return nil, false, ErrUserNotExist{}
	}
	u, err = GetUserByID(ctx, row.UserID)
	return u, row.Merged, err
}
