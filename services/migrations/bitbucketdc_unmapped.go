// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"context"
	"fmt"
	"strings"
	"sync"

	base "forgejo.org/modules/migration"
)

// BitbucketPartial is the status of an item imported with parts gitdepo doesn't map, listed in its reason.
const BitbucketPartial = "partial"

// bitbucketPRNote counts what a pull request carried that gitdepo imports only in part.
type bitbucketPRNote struct {
	Number       int64
	Outdated     int // inline comments imported as outdated
	DroppedTasks int // open tasks on inline comments the uploader couldn't place
}

// bitbucketNotes collects the notes of the pull requests of one repository while it is migrated.
type bitbucketNotes struct {
	mu  sync.Mutex
	prs []bitbucketPRNote
}

func (n *bitbucketNotes) add(note bitbucketPRNote) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.prs = append(n.prs, note)
}

type bitbucketNotesKey struct{}

func withBitbucketNotes(ctx context.Context, notes *bitbucketNotes) context.Context {
	return context.WithValue(ctx, bitbucketNotesKey{}, notes)
}

func bitbucketNotesFrom(ctx context.Context) *bitbucketNotes {
	notes, _ := ctx.Value(bitbucketNotesKey{}).(*bitbucketNotes)
	return notes
}

// noteDroppedOpenTasks notes the open tasks among inline comments the uploader drops (it has no diff to anchor them
// to), so the report says why "all tasks resolved" no longer counts them. It does nothing outside a Bitbucket import.
func noteDroppedOpenTasks(ctx context.Context, prNumber int64, comments ...*base.ReviewComment) {
	notes := bitbucketNotesFrom(ctx)
	if notes == nil {
		return
	}
	n := 0
	for _, c := range comments {
		if c.Task == base.TaskOpen {
			n++
		}
	}
	if n > 0 {
		notes.add(bitbucketPRNote{Number: prNumber, DroppedTasks: n})
	}
}

// addBitbucketPRNotes reports the pull requests of a migrated repository that were imported in part.
func addBitbucketPRNotes(report *BitbucketImportReport, repo *BitbucketImportItem, notes *bitbucketNotes) {
	byNumber := map[int64]*bitbucketPRNote{}
	var order []int64
	for _, n := range notes.prs { // the downloader and the uploader note the same pull request apart
		sum := byNumber[n.Number]
		if sum == nil {
			sum = &bitbucketPRNote{Number: n.Number}
			byNumber[n.Number] = sum
			order = append(order, n.Number)
		}
		sum.Outdated += n.Outdated
		sum.DroppedTasks += n.DroppedTasks
	}
	for _, number := range order {
		n := byNumber[number]
		var parts []string
		if n.Outdated > 0 {
			parts = append(parts, fmt.Sprintf("%d outdated inline comment(s), shown as outdated", n.Outdated))
		}
		if n.DroppedTasks > 0 {
			parts = append(parts, fmt.Sprintf("%d open task(s) on inline comments dropped (no merge base or head commit to anchor them to)", n.DroppedTasks))
		}
		report.Items = append(report.Items, &BitbucketImportItem{
			Kind: "pull_request", Bitbucket: fmt.Sprintf("%s #%d", repo.Bitbucket, n.Number), Name: fmt.Sprintf("%s#%d", repo.Name, n.Number),
			Status: BitbucketPartial, Reason: strings.Join(parts, "; "),
		})
	}
}

type bitbucketRefMatcher struct {
	ID        string `json:"id"`
	DisplayID string `json:"displayId"`
	Type      struct {
		ID string `json:"id"`
	} `json:"type"`
}

func (m bitbucketRefMatcher) String() string {
	if m.Type.ID == "ANY_REF" {
		return "any branch"
	}
	return strings.ToLower(m.Type.ID) + " " + m.DisplayID
}

// bitbucketMergeConfig is the merge strategy configuration of a project or repository; Type says where it is set
// (DEFAULT, PROJECT or REPOSITORY).
type bitbucketMergeConfig struct {
	Type            string `json:"type"`
	DefaultStrategy struct {
		ID string `json:"id"`
	} `json:"defaultStrategy"`
	Strategies []struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
	} `json:"strategies"`
}

func (c bitbucketMergeConfig) String() string {
	var enabled []string
	for _, s := range c.Strategies {
		if s.Enabled {
			enabled = append(enabled, s.ID)
		}
	}
	return fmt.Sprintf("merge strategies %s, default %s", strings.Join(enabled, ", "), c.DefaultStrategy.ID)
}
