// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"forgejo.org/models/db"

	"xorm.io/builder"
)

// RepoIndexerType specifies the repository indexer type
type RepoIndexerType int //revive:disable-line:exported

const (
	// RepoIndexerTypeCode code indexer
	RepoIndexerTypeCode RepoIndexerType = iota // 0
	// RepoIndexerTypeStats repository stats indexer
	RepoIndexerTypeStats // 1
)

// RepoIndexerStatus status of a repo's entry in the repo indexer
// For now, implicitly refers to default branch
type RepoIndexerStatus struct { //revive:disable-line:exported
	ID          int64           `xorm:"pk autoincr"`
	RepoID      int64           `xorm:"INDEX(s)"`
	CommitSha   string          `xorm:"VARCHAR(64)"`
	IndexerType RepoIndexerType `xorm:"INDEX(s) NOT NULL DEFAULT 0"`
	// IndexSet is the code index set (CodeIndexSet.Name) of a code status row: "" with one set
	IndexSet string `xorm:"VARCHAR(32) NOT NULL DEFAULT ''"`
}

// RepoIndexerBranch is the commit a non-default branch was last indexed at
type RepoIndexerBranch struct { //revive:disable-line:exported
	ID        int64  `xorm:"pk autoincr"`
	RepoID    int64  `xorm:"UNIQUE(s) NOT NULL"`
	Branch    string `xorm:"UNIQUE(s) VARCHAR(255) NOT NULL"`
	IndexSet  string `xorm:"UNIQUE(s) VARCHAR(32) NOT NULL DEFAULT ''"`
	CommitSha string `xorm:"VARCHAR(64)"`
}

func init() {
	db.RegisterModel(new(RepoIndexerStatus))
	db.RegisterModel(new(RepoIndexerBranch))
}

// GetIndexerBranches returns the indexed commit of each non-default branch of a repo
func GetIndexerBranches(ctx context.Context, repoID int64) (map[string]string, error) {
	rows := make([]*RepoIndexerBranch, 0, 5)
	if err := db.GetEngine(ctx).Where("repo_id = ? AND index_set = ?", repoID, CodeIndexSetOf(ctx)).Find(&rows); err != nil {
		return nil, err
	}
	branches := make(map[string]string, len(rows))
	for _, row := range rows {
		branches[row.Branch] = row.CommitSha
	}
	return branches, nil
}

// SetIndexerBranch records the indexed commit of a branch
func SetIndexerBranch(ctx context.Context, repoID int64, branch, sha string) error {
	set := CodeIndexSetOf(ctx)
	n, err := db.GetEngine(ctx).Where("repo_id = ? AND branch = ? AND index_set = ?", repoID, branch, set).Cols("commit_sha").Update(&RepoIndexerBranch{CommitSha: sha})
	if err != nil || n > 0 {
		return err
	}
	_, err = db.GetEngine(ctx).Insert(&RepoIndexerBranch{RepoID: repoID, Branch: branch, IndexSet: set, CommitSha: sha})
	return err
}

// DeleteIndexerBranches forgets the given branches, or all branches of the repo if none are given
func DeleteIndexerBranches(ctx context.Context, repoID int64, branches ...string) error {
	sess := db.GetEngine(ctx).Where("repo_id = ? AND index_set = ?", repoID, CodeIndexSetOf(ctx))
	if len(branches) > 0 {
		sess = sess.In("branch", branches)
	}
	_, err := sess.Delete(new(RepoIndexerBranch))
	return err
}

// GetUnindexedRepos returns repos which do not have an indexer status
func GetUnindexedRepos(ctx context.Context, indexerType RepoIndexerType, maxRepoID int64, page, pageSize int) ([]int64, error) {
	ids := make([]int64, 0, 50)
	cond := builder.Cond(builder.IsNull{
		"repo_indexer_status.id",
	}).And(builder.Eq{
		"repository.is_empty":     false,
		"repository.trashed_unix": 0,
	})
	sess := db.GetEngine(ctx).Table("repository").Join("LEFT OUTER", "repo_indexer_status", "repository.id = repo_indexer_status.repo_id AND repo_indexer_status.indexer_type = ?", indexerType)
	if maxRepoID > 0 {
		cond = builder.And(cond, builder.Lte{
			"repository.id": maxRepoID,
		})
	}
	if page >= 0 && pageSize > 0 {
		start := 0
		if page > 0 {
			start = (page - 1) * pageSize
		}
		sess.Limit(pageSize, start)
	}

	sess.Where(cond).Cols("repository.id").Desc("repository.id")
	err := sess.Find(&ids)
	return ids, err
}

// GetIndexerStatus loads repo codes indxer status
func GetIndexerStatus(ctx context.Context, repo *Repository, indexerType RepoIndexerType) (*RepoIndexerStatus, error) {
	switch indexerType {
	case RepoIndexerTypeCode:
		if repo.CodeIndexerStatus != nil {
			return repo.CodeIndexerStatus, nil
		}
	case RepoIndexerTypeStats:
		if repo.StatsIndexerStatus != nil {
			return repo.StatsIndexerStatus, nil
		}
	}
	status := &RepoIndexerStatus{RepoID: repo.ID}
	if has, err := db.GetEngine(ctx).Where("`indexer_type` = ? AND index_set = ?", indexerType, indexSetOf(ctx, indexerType)).Get(status); err != nil {
		return nil, err
	} else if !has {
		status.IndexerType = indexerType
		status.IndexSet = indexSetOf(ctx, indexerType)
		status.CommitSha = ""
	}
	switch indexerType {
	case RepoIndexerTypeCode:
		repo.CodeIndexerStatus = status
	case RepoIndexerTypeStats:
		repo.StatsIndexerStatus = status
	}
	return status, nil
}

// ErrIndexerStatusChanged means the stored indexer status is no longer the one this run read at its start: another
// run (one that took the lock while this one was paused past its lease) stored its own result meanwhile.
var ErrIndexerStatusChanged = errors.New("the indexer status changed meanwhile")

// UpdateIndexerStatus stores sha as indexed, only if the stored status is still the one GetIndexerStatus read for
// this repo (it is cached on the repo, so it is the status the run started from); otherwise it changes nothing and
// returns ErrIndexerStatusChanged.
func UpdateIndexerStatus(ctx context.Context, repo *Repository, indexerType RepoIndexerType, sha string) error {
	status, err := GetIndexerStatus(ctx, repo, indexerType)
	if err != nil {
		return fmt.Errorf("UpdateIndexerStatus: Unable to getIndexerStatus for repo: %s Error: %w", repo.FullName(), err)
	}

	if status.ID == 0 {
		// no row was read: insert one, and keep it only if it is the repo's first of this type
		row := &RepoIndexerStatus{RepoID: repo.ID, IndexerType: indexerType, IndexSet: status.IndexSet, CommitSha: sha}
		if err := db.Insert(ctx, row); err != nil {
			return fmt.Errorf("UpdateIndexerStatus: Unable to insert repoIndexerStatus for repo: %s Sha: %s Error: %w", repo.FullName(), sha, err)
		}
		var first int64
		if _, err := db.GetEngine(ctx).Table("repo_indexer_status").Where("repo_id = ? AND indexer_type = ? AND index_set = ?", repo.ID, indexerType, row.IndexSet).
			Select("MIN(id)").Get(&first); err != nil {
			return err
		}
		if first != row.ID {
			if _, err := db.GetEngine(ctx).ID(row.ID).Delete(new(RepoIndexerStatus)); err != nil {
				return err
			}
			return ErrIndexerStatusChanged
		}
		*status = *row
		return nil
	}
	if status.CommitSha == sha {
		return nil // MySQL counts an unchanged row as not updated
	}
	n, err := db.GetEngine(ctx).Where("id = ? AND commit_sha = ?", status.ID, status.CommitSha).Cols("commit_sha").
		Update(&RepoIndexerStatus{CommitSha: sha})
	if err != nil {
		return fmt.Errorf("UpdateIndexerStatus: Unable to update repoIndexerStatus for repo: %s Sha: %s Error: %w", repo.FullName(), sha, err)
	}
	if n != 1 {
		return ErrIndexerStatusChanged
	}
	status.CommitSha = sha
	return nil
}

// DeleteCodeIndexerRows forgets everything the code indexer recorded of a repo: its status row (the ledger entry that
// says the index may hold its documents) and its branch rows. Only the code indexer calls it, once the documents are
// gone from the index.
func DeleteCodeIndexerRows(ctx context.Context, repoID int64) error {
	if err := DeleteIndexerBranches(ctx, repoID); err != nil {
		return err
	}
	_, err := db.GetEngine(ctx).Where("repo_id = ? AND indexer_type = ? AND index_set = ?", repoID, RepoIndexerTypeCode, CodeIndexSetOf(ctx)).Delete(new(RepoIndexerStatus))
	return err
}

// codeIndexOrphanCond matches the code status rows of repositories that are gone or in the trash. A repo's branch
// rows are only written after its status row and deleted before it, so the status rows are the whole ledger.
func codeIndexOrphanCond() builder.Cond {
	return builder.Eq{"indexer_type": RepoIndexerTypeCode}.And(builder.NotExists(builder.Select("1").From("repository").
		Where(builder.Expr("`repository`.id = `repo_indexer_status`.repo_id").And(builder.Eq{"`repository`.trashed_unix": 0}))))
}

// FindCodeIndexOrphans returns, in ascending order and at most limit of them, the IDs above afterID of repositories
// that the code index may still hold documents of but that are deleted or in the trash.
func FindCodeIndexOrphans(ctx context.Context, afterID int64, limit int) ([]int64, error) {
	ids := make([]int64, 0, limit)
	err := db.GetEngine(ctx).Table("repo_indexer_status").Where(codeIndexOrphanCond().And(builder.Gt{"repo_id": afterID})).
		Distinct("repo_id").OrderBy("repo_id").Limit(limit).Find(&ids)
	return ids, err
}

// FilterGoneOrTrashed returns the IDs of ids that have no repository row or whose repository is in the trash.
func FilterGoneOrTrashed(ctx context.Context, ids []int64) ([]int64, error) {
	var gone []int64
	for chunk := range slices.Chunk(ids, 1000) {
		live := make([]int64, 0, len(chunk))
		if err := db.GetEngine(ctx).Table("repository").In("id", chunk).And("trashed_unix = 0").Cols("id").Find(&live); err != nil {
			return nil, err
		}
		for _, id := range chunk {
			if !slices.Contains(live, id) {
				gone = append(gone, id)
			}
		}
	}
	return gone, nil
}

// CodeIndexStats counts the repositories the code indexer should hold (not empty, not trashed), those of them
// indexed at a commit, and the orphans: repositories gone or trashed that the index may still hold.
type CodeIndexStats struct {
	Repositories int64
	Indexed      int64
	Orphans      int64
}

// GetCodeIndexStats counts what CodeIndexStats describes.
func GetCodeIndexStats(ctx context.Context) (*CodeIndexStats, error) {
	stats := &CodeIndexStats{}
	var err error
	if stats.Repositories, err = db.GetEngine(ctx).Where(builder.Eq{"is_empty": false, "trashed_unix": 0}).Count(new(Repository)); err != nil {
		return nil, err
	}
	live := builder.In("repo_id", builder.Select("id").From("repository").Where(builder.Eq{"trashed_unix": 0}))
	if stats.Indexed, err = db.GetEngine(ctx).Table("repo_indexer_status").
		Where(builder.Eq{"indexer_type": RepoIndexerTypeCode, "index_set": CodeIndexSetOf(ctx)}.And(builder.Neq{"commit_sha": ""}, live)).Count(); err != nil {
		return nil, err
	}
	if stats.Orphans, err = db.GetEngine(ctx).Table("repo_indexer_status").Where(codeIndexOrphanCond()).
		Distinct("repo_id").Count(); err != nil {
		return nil, err
	}
	return stats, nil
}
