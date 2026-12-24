// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"

	"forgejo.org/models/db"
)

// BitbucketRef is what a Bitbucket import last saw of a branch or tag of an imported repository in Bitbucket: the tip
// Bitbucket had ("" once Bitbucket no longer has it) and what the import last reported about it. A later run follows
// a branch rewritten in Bitbucket only while gitdepo's tip is still the recorded one, counts as deleted in Bitbucket
// only refs Bitbucket once had, and reports a ref it keeps once per state. SyncFrom is the tip a ref had before an
// import moved it, kept until the push events of the move are sent. A ref name longer than the column has no row,
// which counts as "never seen".
type BitbucketRef struct {
	ID        int64  `xorm:"pk autoincr"`
	RepoID    int64  `xorm:"UNIQUE(s) NOT NULL"`
	Name      string `xorm:"VARCHAR(255) UNIQUE(s) NOT NULL"`
	Bitbucket string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	Reported  string `xorm:"VARCHAR(160) NOT NULL DEFAULT ''"`
	SyncFrom  string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
}

// BitbucketRefNameMax is the longest ref name a BitbucketRef holds.
const BitbucketRefNameMax = 255

func init() {
	db.RegisterModel(new(BitbucketRef))
}

// FindBitbucketRefs returns the recorded refs of the repository by name.
func FindBitbucketRefs(ctx context.Context, repoID int64) (map[string]*BitbucketRef, error) {
	var rows []*BitbucketRef
	if err := db.GetEngine(ctx).Where("repo_id = ?", repoID).Find(&rows); err != nil {
		return nil, err
	}
	refs := make(map[string]*BitbucketRef, len(rows))
	for _, row := range rows {
		refs[row.Name] = row
	}
	return refs, nil
}

// SetBitbucketRef stores what was seen of the ref, given its recorded row (nil if none), and returns the row as
// stored. A name too long to record is not stored: its row has no ID, and writes through it change nothing.
func SetBitbucketRef(ctx context.Context, repoID int64, row *BitbucketRef, name, bitbucket, reported string) (*BitbucketRef, error) {
	switch {
	case len(name) > BitbucketRefNameMax:
		return &BitbucketRef{RepoID: repoID, Name: name}, nil
	case row == nil:
		row = &BitbucketRef{RepoID: repoID, Name: name, Bitbucket: bitbucket, Reported: reported}
		return row, db.Insert(ctx, row)
	case row.Bitbucket == bitbucket && row.Reported == reported:
		return row, nil
	}
	row.Bitbucket, row.Reported = bitbucket, reported
	_, err := db.GetEngine(ctx).ID(row.ID).Cols("bitbucket", "reported").Update(row)
	return row, err
}

// SetBitbucketRefSyncFrom records the tip a ref had before the import moves it, given its recorded row (nil if
// none), and returns the row as stored (see SetBitbucketRef for a name too long to record).
func SetBitbucketRefSyncFrom(ctx context.Context, repoID int64, row *BitbucketRef, name, from string) (*BitbucketRef, error) {
	switch {
	case len(name) > BitbucketRefNameMax:
		return &BitbucketRef{RepoID: repoID, Name: name}, nil
	case row == nil:
		row = &BitbucketRef{RepoID: repoID, Name: name, SyncFrom: from}
		return row, db.Insert(ctx, row)
	}
	row.SyncFrom = from
	_, err := db.GetEngine(ctx).ID(row.ID).Cols("sync_from").Update(row)
	return row, err
}

// ClearBitbucketRefsSyncFrom records that the push events of every moved ref of the repository were sent.
func ClearBitbucketRefsSyncFrom(ctx context.Context, repoID int64) error {
	_, err := db.GetEngine(ctx).Where("repo_id = ? AND sync_from <> ''", repoID).Cols("sync_from").Update(&BitbucketRef{})
	return err
}

// SetBitbucketRefsSyncOwed records whether the branch and release rows of an imported repository still have to be
// brought in step with its refs.
func SetBitbucketRefsSyncOwed(ctx context.Context, repoID int64, owed bool) error {
	_, err := db.GetEngine(ctx).Where("repo_id = ?", repoID).Cols("refs_sync_owed").Update(&BitbucketOrigin{RefsSyncOwed: owed})
	return err
}
