// Copyright 2027 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"bufio"
	"bytes"
	"context"
	"encoding/gob"
	"io"
	"regexp"
	"slices"
	"strings"
)

// CommitListOptions say which commits of a history a CommitList has.
type CommitListOptions struct {
	Commit string // the commit whose history it is
	Not    string // a commit whose history is left out, "" for none
	Path   string // only the commits that changed this path, "" for all
	Follow bool   // with Path: across renames of the file (CommitsByFileFollow), which sets More instead of Total
	Skip   int    // how many commits to leave out at the start
	Limit  int    // how many commits at most
	Count  bool   // with Total
	// History: with how many commits the history of Commit has in all, which a page shows beside any list
	History bool
	// Renames: with Path, the renames in the oldest commit of the list (GetCommitFileRenames)
	Renames bool
	Stat    bool // with the lines each commit added and removed
	Files   bool // with the files each commit changed
	// Query: instead of a page of the history, the commits a search finds (NewSearchCommitsOptions), in every ref with
	// All; Not, Path, Skip and Limit don't apply.
	Query string
	All   bool
	Links bool // with Objects
}

// CommitStat is how many lines a commit added and removed.
type CommitStat struct {
	Additions, Deletions int
}

// CommitList is a part of a history: what a list of commits shows.
type CommitList struct {
	IDs     []string            // of the commits, newest first
	Total   int64               // how many commits the listed history (without Not, of Path) has, with Count
	History int64               // how many commits the history of the commit has, with History
	More    bool                // the history has more commits after these, with Follow
	Renames [][2]string         // with Renames: old and new name
	Stats   []CommitStat        // with Stat: of each commit
	Files   []*CommitFileStatus // with Files: of each commit
	// Objects: with Links, which of the words of the commits' messages that can be an object ID (HashWords) the
	// repository has an object for
	Objects []string
	// Raw has the commits by ID, as git stores them. Set by WriteCommitList for ReadCommitList.
	Raw map[string][]byte

	commits map[string]*Commit
}

// Commits returns the commits of the list, newest first.
func (l *CommitList) Commits() []*Commit {
	commits := make([]*Commit, len(l.IDs))
	for i, id := range l.IDs {
		commits[i] = l.commits[id]
	}
	return commits
}

// MaxHashWords is how many words HashWords returns at most.
const MaxHashWords = 256

var hashWord = regexp.MustCompile(`\b[0-9a-f]{7,64}\b`)

// HashWords returns the words of texts that can be an object ID, full or abbreviated, each once, in their order, at
// most MaxHashWords.
func HashWords(texts ...string) []string {
	var words []string
	seen := map[string]bool{}
	for _, text := range texts {
		for _, word := range hashWord.FindAllString(text, -1) {
			if len(words) == MaxHashWords {
				return words
			}
			if !seen[word] {
				seen[word] = true
				words = append(words, word)
			}
		}
	}
	return words
}

// GetCommitList returns the commits of a history that opts ask for. It is ErrNotExist when the repository has no
// commit opts.Commit.
func (repo *Repository) GetCommitList(ctx context.Context, opts CommitListOptions) (*CommitList, error) {
	commit, err := repo.GetCommit(opts.Commit)
	if err != nil {
		return nil, err
	}
	id := commit.ID.String()
	list := &CommitList{}
	if opts.History {
		if list.History, err = CommitsCount(ctx, CommitsCountOptions{RepoPath: repo.Path, Revision: []string{id}}); err != nil {
			return nil, err
		}
	}
	switch {
	case opts.Query != "":
		commits, err := commit.SearchCommits(NewSearchCommitsOptions(opts.Query, opts.All))
		if err != nil {
			return nil, err
		}
		for _, c := range commits {
			list.IDs = append(list.IDs, c.ID.String())
		}
	case opts.Follow:
		var commits []*Commit
		if commits, list.More, err = repo.CommitsByFileFollow(id, opts.Path, opts.Skip, opts.Limit); err != nil {
			return nil, err
		}
		for _, c := range commits {
			list.IDs = append(list.IDs, c.ID.String())
		}
	default:
		if opts.Count && opts.History && opts.Not == "" && opts.Path == "" {
			list.Total = list.History
		} else if opts.Count {
			count := CommitsCountOptions{RepoPath: repo.Path, Not: opts.Not, Revision: []string{id}}
			if opts.Path != "" {
				count.RelPath = []string{opts.Path}
			}
			if list.Total, err = CommitsCount(ctx, count); err != nil {
				return nil, err
			}
		}
		if !opts.Count || list.Total > int64(opts.Skip) {
			cmd := NewCommand(ctx, "rev-list").AddOptionFormat("--max-count=%d", opts.Limit).AddOptionFormat("--skip=%d", opts.Skip).AddDynamicArguments(id)
			if opts.Not != "" {
				cmd.AddOptionValues("--not", opts.Not)
			}
			if opts.Path != "" {
				cmd.AddDashesAndList(opts.Path)
			}
			stdout, _, err := cmd.RunStdString(&RunOpts{Dir: repo.Path})
			if err != nil {
				return nil, err
			}
			list.IDs = strings.Fields(stdout)
		}
	}
	if list.Raw, err = repo.rawCommits(ctx, slices.Compact(slices.Sorted(slices.Values(list.IDs)))); err != nil {
		return nil, err
	}
	if opts.Renames && opts.Path != "" && len(list.IDs) > 0 {
		if list.Renames, err = GetCommitFileRenames(ctx, repo.Path, list.IDs[len(list.IDs)-1]); err != nil {
			return nil, err
		}
	}
	for _, id := range list.IDs {
		if opts.Files {
			status, err := GetCommitFileStatus(ctx, repo.Path, id)
			if err != nil {
				return nil, err
			}
			list.Files = append(list.Files, status)
		}
		if opts.Stat {
			_, additions, deletions, err := repo.GetCommitShortStat(id)
			if err != nil {
				return nil, err
			}
			list.Stats = append(list.Stats, CommitStat{additions, deletions})
		}
	}
	if opts.Links {
		commits, err := decodeCommits(repo, list.Raw)
		if err != nil {
			return nil, err
		}
		messages := make([]string, len(list.IDs))
		for i, id := range list.IDs {
			messages[i] = commits[id].CommitMessage
		}
		if words := HashWords(messages...); len(words) > 0 {
			found, err := repo.hasObjects(words)
			if err != nil {
				return nil, err
			}
			for i, word := range words {
				if found[i] {
					list.Objects = append(list.Objects, word)
				}
			}
		}
	}
	return list, nil
}

// WriteCommitList writes GetCommitList's result to w, for ReadCommitList.
func (repo *Repository) WriteCommitList(ctx context.Context, opts CommitListOptions, w io.Writer) error {
	list, err := repo.GetCommitList(ctx, opts)
	if err != nil {
		return err
	}
	return writeSized(w, list)
}

// ReadCommitList reads the output of WriteCommitList to its end, so an output that was cut off is an error. The
// commits belong to repo, which may be nil.
func ReadCommitList(repo *Repository, r io.Reader) (*CommitList, error) {
	br := bufio.NewReader(r)
	encoded, err := readSized(br)
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(io.Discard, br); err != nil { // the error of a pod that failed after its answer
		return nil, err
	}
	list := &CommitList{}
	if err := gob.NewDecoder(bytes.NewReader(encoded)).Decode(list); err != nil {
		return nil, err
	}
	if list.commits, err = decodeCommits(repo, list.Raw); err != nil {
		return nil, err
	}
	list.Raw = nil
	for _, id := range list.IDs {
		if list.commits[id] == nil {
			return nil, io.ErrUnexpectedEOF
		}
	}
	return list, nil
}
