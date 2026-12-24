// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"
)

// The phases of a repository's Bitbucket import, in order. The phase is where a later run resumes.
const (
	BitbucketPhaseGit          = "git"           // the repository is (being) created and its git data cloned
	BitbucketPhasePullRequests = "pull_requests" // the git data is in; pull requests up to PullRequest are complete
	BitbucketPhaseStatuses     = "statuses"      // the pull requests are in; the build statuses are being copied
)

// BitbucketImportCursor is where the import of a Bitbucket repository stopped. It exists from the moment the import
// of the repository starts until its BitbucketOrigin row is written, in the same transaction that deletes it, so a
// repository with a cursor is a partial import that a later run resumes. RepoID is 0 until the repository exists.
type BitbucketImportCursor struct {
	ID          int64              `xorm:"pk autoincr"`
	ProjectKey  string             `xorm:"UNIQUE(s) NOT NULL"` // upper case
	Slug        string             `xorm:"UNIQUE(s) NOT NULL"` // lower case
	Server      string             `xorm:"UNIQUE(s) NOT NULL"`
	RepoID      int64              `xorm:"INDEX NOT NULL DEFAULT 0"`
	Phase       string             `xorm:"NOT NULL"`
	PullRequest int64              `xorm:"NOT NULL DEFAULT 0"` // the highest Bitbucket pull request ID imported with its comments and reviews
	PullUpdated int64              `xorm:"NOT NULL DEFAULT 0"` // Bitbucket ms: the server time, less a minute, at which the first run that stored pull requests listed them
	UpdatedUnix timeutil.TimeStamp `xorm:"updated"`
}

func init() {
	db.RegisterModel(new(BitbucketImportCursor))
}

// GetBitbucketImportCursor returns the cursor of the Bitbucket repository, or nil if it has none.
func GetBitbucketImportCursor(ctx context.Context, server, key, slug string) (*BitbucketImportCursor, error) {
	c := new(BitbucketImportCursor)
	if has, err := db.GetEngine(ctx).Where("project_key = ? AND slug = ? AND server = ?", key, slug, server).Get(c); err != nil || !has {
		return nil, err
	}
	return c, nil
}

// StartBitbucketImportCursor replaces any cursor of the Bitbucket repository with one at the git phase.
func StartBitbucketImportCursor(ctx context.Context, server, key, slug string) (*BitbucketImportCursor, error) {
	c := &BitbucketImportCursor{ProjectKey: key, Slug: slug, Server: server, Phase: BitbucketPhaseGit}
	return c, db.WithTx(ctx, func(ctx context.Context) error {
		if _, err := db.GetEngine(ctx).Where("project_key = ? AND slug = ? AND server = ?", key, slug, server).Delete(new(BitbucketImportCursor)); err != nil {
			return err
		}
		return db.Insert(ctx, c)
	})
}

// DeleteBitbucketImportCursor deletes the cursor with the ID.
func DeleteBitbucketImportCursor(ctx context.Context, id int64) error {
	_, err := db.GetEngine(ctx).ID(id).Delete(new(BitbucketImportCursor))
	return err
}

// UpdateBitbucketImportCursor stores the cursor's repository, phase and pull request.
func UpdateBitbucketImportCursor(ctx context.Context, c *BitbucketImportCursor) error {
	_, err := db.GetEngine(ctx).ID(c.ID).Cols("repo_id", "phase", "pull_request", "pull_updated").Update(c)
	return err
}

// FinishBitbucketImport records the origin of the imported repository and deletes its cursor, in one transaction.
func FinishBitbucketImport(ctx context.Context, c *BitbucketImportCursor) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		if err := db.Insert(ctx, &BitbucketOrigin{RepoID: c.RepoID, ProjectKey: c.ProjectKey, Slug: c.Slug, Server: c.Server, PullUpdated: c.PullUpdated}); err != nil {
			return err
		}
		_, err := db.GetEngine(ctx).ID(c.ID).Delete(new(BitbucketImportCursor))
		return err
	})
}
