// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package indexer

import (
	"context"
	"errors"
	"slices"

	audit_model "forgejo.org/models/audit"
	repo_model "forgejo.org/models/repo"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/setting"
)

// ErrCodeSearchDisabled is returned by the code index actions while the code indexer is off.
var ErrCodeSearchDisabled = errors.New("code search is not enabled")

// CodeIndexStatus is what the admin page and API show of the code index.
type CodeIndexStatus struct {
	Type      string
	Available bool
	repo_model.CodeIndexStats
	// Queued is the number of repositories waiting in this instance's queue.
	Queued int
	// Sets are the index sets of the search pods, with two of them (blue/green).
	Sets []*code_indexer.IndexSetStatus
}

// GetCodeIndexStatus returns the state of the code index; it fails with ErrCodeSearchDisabled while it is off.
func GetCodeIndexStatus(ctx context.Context) (*CodeIndexStatus, error) {
	if !setting.Indexer.RepoIndexerEnabled {
		return nil, ErrCodeSearchDisabled
	}
	stats, err := repo_model.GetCodeIndexStats(code_indexer.ActiveSetContext(ctx))
	if err != nil {
		return nil, err
	}
	sets, err := code_indexer.IndexSets(ctx)
	if err != nil {
		return nil, err
	}
	return &CodeIndexStatus{
		Type:           setting.Indexer.RepoType,
		Available:      code_indexer.IsAvailable(ctx),
		CodeIndexStats: *stats,
		Queued:         code_indexer.QueueLength(),
		Sets:           sets,
	}, nil
}

// ChangeCodeIndexSet runs an action on an index set of the search pods: rebuild (empty it and index every
// repository into it), switch (make search answer from it, once complete) or empty. It is recorded before it runs;
// code_indexer.ErrIndexSetNotReady when the set's state forbids it, code_indexer.ErrUnknownIndexSet for a set
// that isn't configured.
func ChangeCodeIndexSet(ctx context.Context, set, action string) error {
	if !setting.Indexer.RepoIndexerEnabled {
		return ErrCodeSearchDisabled
	}
	run, record := map[string]func(context.Context, string) error{
		"rebuild": code_indexer.StartRebuild,
		"switch":  code_indexer.SwitchSet,
		"empty":   code_indexer.EmptySet,
	}[action], map[string]string{
		"rebuild": "admin.code_search.set_rebuild_started",
		"switch":  "admin.code_search.set_switched",
		"empty":   "admin.code_search.set_emptied",
	}[action]
	if run == nil {
		return code_indexer.ErrUnknownIndexSet
	}
	// refuse what the set's state already rules out before recording, so a refusal leaves no entry
	sets, err := code_indexer.IndexSets(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(sets, func(s *code_indexer.IndexSetStatus) bool { return s.Name == set })
	if i < 0 {
		return code_indexer.ErrUnknownIndexSet
	} else if sets[i].State == repo_model.CodeIndexSetActive || (action == "switch" && !sets[i].Ready()) {
		return code_indexer.ErrIndexSetNotReady
	}
	if err := recordCodeIndex(ctx, record, set, nil); err != nil {
		return err
	}
	return run(ctx, set)
}

// ReindexCode queues repo (nil: every repository) to be dropped from the code index and indexed again, and
// returns how many repositories were queued. It is recorded before anything is queued.
func ReindexCode(ctx context.Context, repo *repo_model.Repository) (int, error) {
	if !setting.Indexer.RepoIndexerEnabled {
		return 0, ErrCodeSearchDisabled
	}
	if repo != nil {
		if err := repo_model.RecordRepo(ctx, "admin.code_search.reindexed", repo, nil); err != nil {
			return 0, err
		}
		return 1, code_indexer.ReindexRepo(repo.ID)
	}
	if err := recordCodeIndex(ctx, "admin.code_search.reindexed", "all repositories", nil); err != nil {
		return 0, err
	}
	return code_indexer.ReindexAll(ctx)
}

// PurgeCodeOrphans queues the repositories that are deleted or in the trash but may still be in the code index, so
// that their documents are dropped, and returns how many. It is recorded, with the number found, before anything is
// queued.
func PurgeCodeOrphans(ctx context.Context) (int, error) {
	if !setting.Indexer.RepoIndexerEnabled {
		return 0, ErrCodeSearchDisabled
	}
	stats, err := repo_model.GetCodeIndexStats(ctx)
	if err != nil {
		return 0, err
	}
	if err := recordCodeIndex(ctx, "admin.code_search.orphans_purged", "code index", map[string]any{"counts": map[string]int64{"repositories": stats.Orphans}}); err != nil {
		return 0, err
	}
	return code_indexer.PurgeOrphans(ctx)
}

func recordCodeIndex(ctx context.Context, action, name string, data map[string]any) error {
	return audit_model.Record(ctx, audit_model.Event{
		Action: action, Result: audit_model.ResultSuccess, TargetType: "code_index", TargetName: name, Data: data,
	})
}
