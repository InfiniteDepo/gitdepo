// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"forgejo.org/modules/util"
)

// BitbucketPartial is the status of an item imported with parts gitdepo doesn't map, listed in its reason.
const BitbucketPartial = "partial"

// bitbucketPRNote counts what a pull request carried that gitdepo imports only in part.
type bitbucketPRNote struct {
	Number   int64
	Tasks    int // imported as comments: their open or resolved state is lost
	Outdated int // inline comments imported as outdated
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

// addBitbucketPRNotes reports the pull requests of a migrated repository that were imported in part.
func addBitbucketPRNotes(report *BitbucketImportReport, repo *BitbucketImportItem, notes *bitbucketNotes) {
	for _, n := range notes.prs {
		var parts []string
		if n.Tasks > 0 {
			parts = append(parts, fmt.Sprintf("%d task(s) imported as comments, open or resolved state not kept", n.Tasks))
		}
		if n.Outdated > 0 {
			parts = append(parts, fmt.Sprintf("%d outdated inline comment(s), shown as outdated", n.Outdated))
		}
		report.Items = append(report.Items, &BitbucketImportItem{
			Kind: "pull_request", Bitbucket: fmt.Sprintf("%s #%d", repo.Bitbucket, n.Number), Name: fmt.Sprintf("%s#%d", repo.Name, n.Number),
			Status: BitbucketPartial, Reason: strings.Join(parts, "; "),
		})
	}
}

type bitbucketRefMatcher struct {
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

// planPullRequestSettings lists the pull request settings of a project or repository gitdepo doesn't import yet:
// default reviewers, required builds, merge strategies and merge checks. Each is reported as unmapped and never
// blocks the import. A list the server doesn't serve (an older version, a disabled app) is left out.
func (p *bitbucketPlanner) planPullRequestSettings(owner *BitbucketImportItem, path string) error {
	report := func(kind, what string) {
		p.add(&BitbucketImportItem{Kind: kind, Bitbucket: util.StripControl(owner.Bitbucket + " " + what), Target: owner.Name}, BitbucketSkipped, "unmapped")
	}
	isRepo := owner.Kind == "repository"

	var conditions []struct {
		ID    int64 `json:"id"`
		Scope struct {
			Type string `json:"type"`
		} `json:"scope"`
		SourceRefMatcher bitbucketRefMatcher `json:"sourceRefMatcher"`
		TargetRefMatcher bitbucketRefMatcher `json:"targetRefMatcher"`
		Reviewers        []bitbucketUser     `json:"reviewers"`
		ReviewerGroups   []struct {
			Name string `json:"name"`
		} `json:"reviewerGroups"`
		RequiredApprovals int `json:"requiredApprovals"`
	}
	if err := p.d.callAPI("default-reviewers/1.0/"+path+"/conditions", nil, &conditions); err != nil && !errors.Is(err, errBitbucketNotFound) {
		return err
	}
	for _, c := range conditions {
		if isRepo && c.Scope.Type != "REPOSITORY" {
			continue // a project's condition, reported with the project
		}
		var names []string
		for _, u := range c.Reviewers {
			names = append(names, u.Name)
		}
		for _, g := range c.ReviewerGroups {
			names = append(names, "group "+g.Name)
		}
		report("default_reviewers", fmt.Sprintf("default reviewers %d: from %s to %s: %s, %d approval(s)",
			c.ID, c.SourceRefMatcher, c.TargetRefMatcher, strings.Join(names, ", "), c.RequiredApprovals))
	}

	if !isRepo {
		var settings struct {
			MergeConfig bitbucketMergeConfig `json:"mergeConfig"`
		}
		if err := p.d.callAPI("api/1.0/"+path+"/settings/pull-requests/git", nil, &settings); err != nil && !errors.Is(err, errBitbucketNotFound) {
			return err
		}
		if settings.MergeConfig.Type == "PROJECT" {
			report("merge_strategies", settings.MergeConfig.String())
		}
		return nil
	}

	builds, err := callAPIPaged[struct {
		ID              int64               `json:"id"`
		BuildParentKeys []string            `json:"buildParentKeys"`
		RefMatcher      bitbucketRefMatcher `json:"refMatcher"`
	}](p.d, "required-builds/latest/"+path+"/conditions")
	if err != nil && !errors.Is(err, errBitbucketNotFound) {
		return err
	}
	for _, b := range builds {
		report("required_builds", fmt.Sprintf("required builds %d: %s on %s", b.ID, strings.Join(b.BuildParentKeys, ", "), b.RefMatcher))
	}

	var settings struct {
		MergeConfig              bitbucketMergeConfig `json:"mergeConfig"`
		RequiredApprovers        int                  `json:"requiredApprovers"`
		RequiredAllApprovers     bool                 `json:"requiredAllApprovers"`
		NeedsWork                bool                 `json:"needsWork"`
		RequiredAllTasksComplete bool                 `json:"requiredAllTasksComplete"`
		RequiredSuccessfulBuilds int                  `json:"requiredSuccessfulBuilds"`
	}
	if err := p.d.callAPI("api/1.0/"+path+"/settings/pull-requests", nil, &settings); err != nil && !errors.Is(err, errBitbucketNotFound) {
		return err
	}
	if settings.MergeConfig.Type == "REPOSITORY" {
		report("merge_strategies", settings.MergeConfig.String())
	}
	var checks []string
	if settings.RequiredApprovers > 0 {
		checks = append(checks, fmt.Sprintf("%d approval(s)", settings.RequiredApprovers))
	}
	if settings.RequiredAllApprovers {
		checks = append(checks, "all reviewers approve")
	}
	if settings.NeedsWork {
		checks = append(checks, `no "needs work"`)
	}
	if settings.RequiredAllTasksComplete {
		checks = append(checks, "all tasks resolved")
	}
	if settings.RequiredSuccessfulBuilds > 0 {
		checks = append(checks, fmt.Sprintf("%d successful build(s)", settings.RequiredSuccessfulBuilds))
	}
	if len(checks) > 0 {
		report("merge_checks", "merge checks: "+strings.Join(checks, ", "))
	}
	return nil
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
