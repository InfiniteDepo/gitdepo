// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"

	"forgejo.org/models/db"
)

// The kinds of a BitbucketImported row.
const (
	BitbucketImportedPull     = 1 // BitbucketID is the pull request ID, LocalID the issue
	BitbucketImportedComment  = 2 // BitbucketID is the comment ID, LocalID the comment (plain or inline)
	BitbucketImportedReviewer = 3 // BitbucketID is the reviewer's Bitbucket user ID, LocalID their latest imported review (0 for none)
)

// BitbucketImported links a pull request, a comment or a reviewer's state that a Bitbucket import wrote to its
// Bitbucket ID, so a later run updates it in place. Source is a digest of what Bitbucket had, Local one of what the
// import wrote; a row whose Local digest no longer matches was changed in gitdepo since. PrefixLen is the length of
// the text gitdepo put before Bitbucket's in a comment (the quote of a reply).
type BitbucketImported struct {
	ID          int64  `xorm:"pk autoincr"`
	RepoID      int64  `xorm:"INDEX NOT NULL"`
	IssueID     int64  `xorm:"UNIQUE(s) NOT NULL"`
	Kind        int    `xorm:"UNIQUE(s) NOT NULL"`
	BitbucketID int64  `xorm:"UNIQUE(s) NOT NULL"`
	LocalID     int64  `xorm:"NOT NULL DEFAULT 0"`
	Source      string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	Local       string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	PrefixLen   int    `xorm:"NOT NULL DEFAULT 0"`
}

func init() {
	db.RegisterModel(new(BitbucketImported))
}

// SaveBitbucketImported inserts the row, or replaces the one of the same issue, kind and Bitbucket ID.
func SaveBitbucketImported(ctx context.Context, row *BitbucketImported) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := db.GetEngine(ctx).Where("issue_id = ? AND kind = ? AND bitbucket_id = ?", row.IssueID, row.Kind, row.BitbucketID).Delete(new(BitbucketImported)); err != nil {
			return err
		}
		row.ID = 0
		return db.Insert(ctx, row)
	})
}

// DeleteBitbucketImported deletes the row with the ID.
func DeleteBitbucketImported(ctx context.Context, id int64) error {
	_, err := db.GetEngine(ctx).ID(id).Delete(new(BitbucketImported))
	return err
}

// DeleteBitbucketImportedOfIssue deletes the rows of an issue.
func DeleteBitbucketImportedOfIssue(ctx context.Context, issueID int64) error {
	_, err := db.GetEngine(ctx).Where("issue_id = ?", issueID).Delete(new(BitbucketImported))
	return err
}

// GetBitbucketImportedPulls returns the imported pull requests of the repository by Bitbucket ID.
func GetBitbucketImportedPulls(ctx context.Context, repoID int64) (map[int64]*BitbucketImported, error) {
	var rows []*BitbucketImported
	if err := db.GetEngine(ctx).Where("repo_id = ? AND kind = ?", repoID, BitbucketImportedPull).Find(&rows); err != nil {
		return nil, err
	}
	pulls := make(map[int64]*BitbucketImported, len(rows))
	for _, row := range rows {
		pulls[row.BitbucketID] = row
	}
	return pulls, nil
}

// FindBitbucketImported returns the rows of the kind of an issue, by Bitbucket ID.
func FindBitbucketImported(ctx context.Context, issueID int64, kind int) (map[int64]*BitbucketImported, error) {
	var rows []*BitbucketImported
	if err := db.GetEngine(ctx).Where("issue_id = ? AND kind = ?", issueID, kind).Find(&rows); err != nil {
		return nil, err
	}
	found := make(map[int64]*BitbucketImported, len(rows))
	for _, row := range rows {
		found[row.BitbucketID] = row
	}
	return found, nil
}
