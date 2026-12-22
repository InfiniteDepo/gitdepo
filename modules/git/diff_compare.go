// Copyright 2025 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later
package git

import (
	"slices"
	"strings"
)

// CheckIfDiffDiffers returns if the changes of newCommitID over newMergeBase differ from the changes of oldCommitID
// over oldMergeBase, the diff a reviewer saw. They are the same only if replaying the old changes onto newMergeBase
// (a 3-way merge with oldMergeBase as its base, as a rebase or merging the base branch does) gives exactly the tree
// of newCommitID, so commit IDs, messages and line numbers don't matter but every byte of the result does. A
// conflict counts as changed, and so does a Git without merge-tree --merge-base (before 2.40) when the merge bases
// differ.
func (repo *Repository) CheckIfDiffDiffers(oldMergeBase, oldCommitID, newMergeBase, newCommitID string, env []string) (hasChanged bool, err error) {
	want, ok, err := repo.replayTree(oldMergeBase, oldCommitID, newMergeBase, env)
	if !ok || err != nil {
		return true, err
	}
	stdout, _, err := NewCommand(repo.Ctx, "rev-parse").AddDynamicArguments(want, newCommitID+"^{tree}").RunStdString(&RunOpts{Dir: repo.Path, Env: env})
	if err != nil {
		return true, err
	}
	trees := strings.Fields(stdout)
	return len(trees) != 2 || trees[0] != trees[1], nil
}

// DiffDiffersPaths returns the files whose changes differ between the two diffs CheckIfDiffDiffers compares. all is
// true when they can't be told apart file by file (a conflict, or a Git before 2.40 when the merge bases differ):
// then every file counts as changed.
func (repo *Repository) DiffDiffersPaths(oldMergeBase, oldCommitID, newMergeBase, newCommitID string, env []string) (paths []string, all bool, err error) {
	want, ok, err := repo.replayTree(oldMergeBase, oldCommitID, newMergeBase, env)
	if !ok || err != nil {
		return nil, true, err
	}
	stdout, _, err := NewCommand(repo.Ctx, "diff-tree", "-r", "--name-only", "-z", "--no-renames").
		AddDynamicArguments(want, newCommitID+"^{tree}").RunStdString(&RunOpts{Dir: repo.Path, Env: env})
	if err != nil {
		return nil, true, err
	}
	for p := range strings.SplitSeq(stdout, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, false, nil
}

// replayTree returns the tree the changes of oldCommitID over oldMergeBase give when replayed onto newMergeBase. ok
// is false when that tree can't be built: a conflict, or a Git before 2.40 when the merge bases differ.
func (repo *Repository) replayTree(oldMergeBase, oldCommitID, newMergeBase string, env []string) (tree string, ok bool, err error) {
	if oldMergeBase == newMergeBase {
		return oldCommitID + "^{tree}", true, nil
	}
	if CheckGitVersionAtLeast("2.40") != nil {
		return "", false, nil
	}
	stdout, _, err := NewCommand(repo.Ctx, "merge-tree", "--write-tree", "--no-messages").
		AddOptionFormat("--merge-base=%s", oldMergeBase).
		AddDynamicArguments(newMergeBase, oldCommitID).
		RunStdString(&RunOpts{Dir: repo.Path, Env: env})
	if IsErrorExitCode(err, 1) {
		return "", false, nil // conflict
	} else if err != nil {
		return "", false, err
	}
	tree, _, _ = strings.Cut(stdout, "\n")
	return tree, true, nil
}

// RescopedCommits returns the commits a move of a tip from oldCommitID to newCommitID adds and removes, leaving out
// the commits of exclude (the base branch of a pull request, may be empty), oldest first. Each list holds at most
// limit commits (the newest ones); more is true when one of them was cut.
func (repo *Repository) RescopedCommits(oldCommitID, newCommitID, exclude string, limit int, env []string) (added, removed []string, more bool, err error) {
	not := []string{oldCommitID}
	if exclude != "" {
		not = append(not, exclude)
	}
	added, moreAdded, err := repo.revList([]string{newCommitID}, not, limit, env)
	if err != nil {
		return nil, nil, false, err
	}
	not[0] = newCommitID
	removed, moreRemoved, err := repo.revList([]string{oldCommitID}, not, limit, env)
	if err != nil {
		return nil, nil, false, err
	}
	return added, removed, moreAdded || moreRemoved, nil
}

// TargetRescopedCommits returns the commits a pull request with the given head gains and loses when its target moves
// from oldTarget to newTarget, oldest first and at most limit each (the newest ones; more is true when one was cut).
// Its commits are head minus the target, so it gains what head shares with oldTarget but newTarget lacks, and loses
// what head shares with newTarget but oldTarget lacks.
func (repo *Repository) TargetRescopedCommits(head, oldTarget, newTarget string, limit int, env []string) (added, removed []string, more bool, err error) {
	list := func(target, not string) ([]string, bool, error) {
		stdout, _, err := NewCommand(repo.Ctx, "merge-base", "--all").AddDynamicArguments(head, target).RunStdString(&RunOpts{Dir: repo.Path, Env: env})
		if IsErrorExitCode(err, 1) {
			return nil, false, nil // no common history
		} else if err != nil {
			return nil, false, err
		}
		return repo.revList(strings.Fields(stdout), []string{not}, limit, env)
	}
	added, moreAdded, err := list(oldTarget, newTarget)
	if err != nil {
		return nil, nil, false, err
	}
	removed, moreRemoved, err := list(newTarget, oldTarget)
	if err != nil {
		return nil, nil, false, err
	}
	return added, removed, moreAdded || moreRemoved, nil
}

// revList returns the commits reachable from include but not from exclude, oldest first, at most limit (the newest).
func (repo *Repository) revList(include, exclude []string, limit int, env []string) (ids []string, more bool, err error) {
	if len(include) == 0 {
		return nil, false, nil
	}
	cmd := NewCommand(repo.Ctx, "rev-list").AddOptionFormat("--max-count=%d", limit+1).AddDynamicArguments(include...)
	for _, e := range exclude {
		cmd.AddDynamicArguments("^" + e)
	}
	stdout, _, err := cmd.AddArguments("--").RunStdString(&RunOpts{Dir: repo.Path, Env: env})
	if err != nil {
		return nil, false, err
	}
	ids = strings.Fields(stdout)
	if len(ids) > limit {
		ids, more = ids[:limit], true
	}
	slices.Reverse(ids)
	return ids, more, nil
}
