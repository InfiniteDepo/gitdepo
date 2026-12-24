// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	"context"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// RepoBundle is one git bundle of a repository's branches and tags in the backups storage. A full bundle (FullID 0)
// starts a chain; an incremental one holds the commits since the previous bundle of its chain (FullID), with those
// as its prerequisites. Rows outlive the repository: they are what restores it after a delete.
type RepoBundle struct { //revive:disable-line:exported
	ID     int64 `xorm:"pk autoincr"`
	RepoID int64 `xorm:"INDEX NOT NULL"`
	FullID int64 `xorm:"INDEX NOT NULL DEFAULT 0"`
	// RepoName is the repository's full name when the bundle was written, to find a deleted repository's bundles.
	RepoName      string `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	ObjectFormat  string `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	DefaultBranch string `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	// Refs are every branch and tag tip of the repository at this point (an incremental bundle's header lists only
	// the ones that moved), the state a restore to this bundle sets.
	Refs        map[string]string  `xorm:"JSON TEXT"`
	Path        string             `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	SHA256      string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	Size        int64              `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
}

func init() {
	db.RegisterModel(new(RepoBundle))
}

// IsFull reports whether the bundle starts its chain.
func (b *RepoBundle) IsFull() bool {
	return b.FullID == 0
}

// ChainID is the ID of the full bundle of b's chain.
func (b *RepoBundle) ChainID() int64 {
	if b.IsFull() {
		return b.ID
	}
	return b.FullID
}

// InsertRepoBundle records a written bundle.
func InsertRepoBundle(ctx context.Context, b *RepoBundle) error {
	return db.Insert(ctx, b)
}

// GetRepoBundle returns a bundle by ID.
func GetRepoBundle(ctx context.Context, id int64) (*RepoBundle, error) {
	b := new(RepoBundle)
	if has, err := db.GetEngine(ctx).ID(id).Get(b); err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("repository bundle %d does not exist", id)
	}
	return b, nil
}

// GetLatestRepoBundle returns the newest bundle of a repository, nil if it has none.
func GetLatestRepoBundle(ctx context.Context, repoID int64) (*RepoBundle, error) {
	b := new(RepoBundle)
	if has, err := db.GetEngine(ctx).Where("repo_id = ?", repoID).Desc("id").Get(b); err != nil || !has {
		return nil, err
	}
	return b, nil
}

// GetRepoBundleAt returns the newest bundle of a repository written at or before at, not found if none is.
func GetRepoBundleAt(ctx context.Context, repoID int64, at timeutil.TimeStamp) (*RepoBundle, error) {
	b := new(RepoBundle)
	if has, err := db.GetEngine(ctx).Where("repo_id = ? AND created_unix <= ?", repoID, at).Desc("id").Get(b); err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("repository %d has no bundle at %s", repoID, at.FormatDate())
	}
	return b, nil
}

// FindRepoBundles lists the bundles of a repository, oldest first.
func FindRepoBundles(ctx context.Context, repoID int64) ([]*RepoBundle, error) {
	bundles := make([]*RepoBundle, 0, 8)
	return bundles, db.GetEngine(ctx).Where("repo_id = ?", repoID).Asc("id").Find(&bundles)
}

// GetRepoBundleChain returns the bundles a restore to b applies, in order: its chain's full bundle, then the
// incremental ones up to b.
func GetRepoBundleChain(ctx context.Context, b *RepoBundle) ([]*RepoBundle, error) {
	chain := make([]*RepoBundle, 0, 8)
	return chain, db.GetEngine(ctx).Where(builder.Or(builder.Eq{"id": b.ChainID()},
		builder.Eq{"full_id": b.ChainID()}.And(builder.Lte{"id": b.ID}))).Asc("id").Find(&chain)
}

// FindExpiredRepoBundleChains lists the full bundles whose chain has no bundle written at or after cutoff and is no
// longer needed: a newer chain of the repository exists, or the repository is gone.
func FindExpiredRepoBundleChains(ctx context.Context, cutoff timeutil.TimeStamp) ([]*RepoBundle, error) {
	fulls := make([]*RepoBundle, 0, 8)
	recent := builder.Select("1").From("repo_bundle", "m").Where(builder.Expr(
		"(m.id = repo_bundle.id OR m.full_id = repo_bundle.id) AND m.created_unix >= ?", cutoff,
	))
	newer := builder.Select("1").From("repo_bundle", "n").Where(builder.Expr(
		"n.repo_id = repo_bundle.repo_id AND n.full_id = 0 AND n.id > repo_bundle.id",
	))
	gone := builder.Select("1").From("repository").Where(builder.Expr("repository.id = repo_bundle.repo_id"))
	return fulls, db.GetEngine(ctx).Where(builder.Eq{"full_id": 0}.
		And(builder.NotExists(recent)).
		And(builder.Or(builder.Exists(newer), builder.NotExists(gone)))).Asc("id").Find(&fulls)
}

// DeleteRepoBundleChain removes the rows of a chain; the caller removed its files.
func DeleteRepoBundleChain(ctx context.Context, fullID int64) error {
	_, err := db.GetEngine(ctx).Where(builder.Or(builder.Eq{"id": fullID}, builder.Eq{"full_id": fullID})).Delete(new(RepoBundle))
	return err
}
