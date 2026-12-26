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
	RepoName string `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	// OwnerID and GroupID are the repository's owner and project (0 for the owner's root) when the bundle was written,
	// to find a project's repositories, deleted ones too; OwnerID 0 marks a bundle written before they were recorded.
	OwnerID       int64  `xorm:"NOT NULL DEFAULT 0"`
	GroupID       int64  `xorm:"INDEX NOT NULL DEFAULT 0"`
	ObjectFormat  string `xorm:"VARCHAR(16) NOT NULL DEFAULT ''"`
	DefaultBranch string `xorm:"VARCHAR(255) NOT NULL DEFAULT ''"`
	// Refs are every branch and tag tip of the repository at this point (an incremental bundle's header lists only
	// the ones that moved), the state a restore to this bundle sets.
	Refs        map[string]string  `xorm:"JSON TEXT"`
	Path        string             `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	SHA256      string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	Size        int64              `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`

	// OffClusterUnix is when the file was copied to the off-cluster store, 0 if it wasn't (yet); the copy may not be
	// deleted before OffClusterUntil. A failed copy counts OffClusterAttempts and keeps the reason code of the
	// last failure in OffClusterError (local, upload, checksum or retention; the details are only logged).
	OffClusterUnix     timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
	OffClusterUntil    timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	OffClusterAttempts int                `xorm:"NOT NULL DEFAULT 0"`
	OffClusterError    string             `xorm:"VARCHAR(512) NOT NULL DEFAULT ''"`
	// LocalGone marks a bundle whose local file the local retention deleted while its chain has an off-cluster copy.
	LocalGone bool `xorm:"NOT NULL DEFAULT false"`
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

// FindRepoIDsWithBundlesInGroup lists the repositories, deleted ones too, with a bundle written while they were in the
// project groupID, by ascending ID.
func FindRepoIDsWithBundlesInGroup(ctx context.Context, groupID int64) ([]int64, error) {
	ids := make([]int64, 0, 8)
	return ids, db.GetEngine(ctx).Table("repo_bundle").Where("group_id = ? AND owner_id <> 0", groupID).
		Distinct("repo_id").Asc("repo_id").Find(&ids)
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
	return fulls, db.GetEngine(ctx).Where(builder.Eq{"full_id": 0, "local_gone": false}.
		And(builder.NotExists(recent)).
		And(builder.Or(builder.Exists(newer), builder.NotExists(gone)))).Asc("id").Find(&fulls)
}

// DeleteRepoBundleChain removes the rows of a chain; the caller removed its files.
func DeleteRepoBundleChain(ctx context.Context, fullID int64) error {
	_, err := db.GetEngine(ctx).Where(builder.Or(builder.Eq{"id": fullID}, builder.Eq{"full_id": fullID})).Delete(new(RepoBundle))
	return err
}

// MarkRepoBundleChainLocalGone records that the local files of a chain are deleted while its rows stay for the
// off-cluster copy.
func MarkRepoBundleChainLocalGone(ctx context.Context, fullID int64) error {
	_, err := db.GetEngine(ctx).Where(builder.Or(builder.Eq{"id": fullID}, builder.Eq{"full_id": fullID})).
		Cols("local_gone").Update(&RepoBundle{LocalGone: true})
	return err
}

// FindRepoBundlesToCopy lists the bundles with a local file and no off-cluster copy, oldest first.
func FindRepoBundlesToCopy(ctx context.Context, limit int) ([]*RepoBundle, error) {
	bundles := make([]*RepoBundle, 0, 8)
	return bundles, db.GetEngine(ctx).Where(builder.Eq{"off_cluster_unix": 0, "local_gone": false}.And(builder.Neq{"path": ""})).
		Asc("off_cluster_attempts", "id").Limit(limit).Find(&bundles) // failing ones last, so they never starve new ones
}

// FindFailedRepoBundleCopies lists the bundles whose off-cluster copy failed and isn't done yet, newest first.
func FindFailedRepoBundleCopies(ctx context.Context, limit int) ([]*RepoBundle, error) {
	bundles := make([]*RepoBundle, 0, 8)
	return bundles, db.GetEngine(ctx).Where(builder.Eq{"off_cluster_unix": 0}.And(builder.Gt{"off_cluster_attempts": 0})).
		Desc("id").Limit(limit).Find(&bundles)
}

// SetRepoBundleCopied records the off-cluster copy of a bundle.
func SetRepoBundleCopied(ctx context.Context, id int64, copied, until timeutil.TimeStamp) error {
	_, err := db.GetEngine(ctx).ID(id).Cols("off_cluster_unix", "off_cluster_until", "off_cluster_error").
		Update(&RepoBundle{OffClusterUnix: copied, OffClusterUntil: until})
	return err
}

// SetRepoBundleLocalGone marks one bundle whose local file was deleted while its row stays.
func SetRepoBundleLocalGone(ctx context.Context, id int64) error {
	_, err := db.GetEngine(ctx).ID(id).Cols("local_gone").Update(&RepoBundle{LocalGone: true})
	return err
}

// SetRepoBundleCopyFailed records a failed off-cluster copy of a bundle.
func SetRepoBundleCopyFailed(ctx context.Context, id int64, reason string) error {
	_, err := db.GetEngine(ctx).ID(id).Where("off_cluster_unix = 0").Incr("off_cluster_attempts").
		Cols("off_cluster_error").Update(&RepoBundle{OffClusterError: util.TruncateRunes(reason, 512)})
	return err
}

// FindExpiredOffClusterChains lists the full bundles of chains whose local files are gone and whose off-cluster
// copies are past their retention: no bundle written at or after cutoff, and every copy's immutability ended by now.
func FindExpiredOffClusterChains(ctx context.Context, cutoff, now timeutil.TimeStamp) ([]*RepoBundle, error) {
	fulls := make([]*RepoBundle, 0, 8)
	held := builder.Select("1").From("repo_bundle", "m").Where(builder.Expr(
		"(m.id = repo_bundle.id OR m.full_id = repo_bundle.id) AND (m.created_unix >= ? OR m.off_cluster_until > ?)", cutoff, now,
	))
	return fulls, db.GetEngine(ctx).Where(builder.Eq{"full_id": 0, "local_gone": true}.And(builder.NotExists(held))).
		Asc("id").Find(&fulls)
}
