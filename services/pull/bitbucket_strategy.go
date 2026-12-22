// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pull

import (
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/util"
)

// bitbucketStrategies maps every merge strategy ID of Bitbucket Data Center to the gitdepo merge style that merges
// the same way, or to "" with the reason it has none. It is the one mapping between the two.
var bitbucketStrategies = []struct {
	ID     string
	Style  repo_model.MergeStyle
	Reason string
}{
	{ID: "no-ff", Style: repo_model.MergeStyleMerge},              // always a merge commit
	{ID: "ff-only", Style: repo_model.MergeStyleFastForwardOnly},  // fast-forward, else refused
	{ID: "squash", Style: repo_model.MergeStyleSquash},            // one new commit on the target
	{ID: "rebase-no-ff", Style: repo_model.MergeStyleRebaseMerge}, // rebase, then a merge commit
	{ID: "rebase-ff-only", Style: repo_model.MergeStyleRebase},    // rebase, then fast-forward
	{ID: "ff", Reason: "gitdepo has no merge that fast-forwards when it can and creates a merge commit otherwise; use no-ff or ff-only"},
	{ID: "squash-ff-only", Reason: "gitdepo has no squash that requires a fast-forward; use squash"},
}

// MergeStyleOfBitbucketStrategy returns the merge style of a Bitbucket merge strategy ID. An unsupported or unknown
// ID returns an error wrapping util.ErrInvalidArgument that names the ID and, for a known one, what to use instead.
func MergeStyleOfBitbucketStrategy(id string) (repo_model.MergeStyle, error) {
	for _, s := range bitbucketStrategies {
		if s.ID != id {
			continue
		}
		if s.Style == "" {
			return "", util.NewInvalidArgumentErrorf("the merge strategy %q is not supported: %s", id, s.Reason)
		}
		return s.Style, nil
	}
	return "", util.NewInvalidArgumentErrorf("unknown merge strategy %q", id)
}

// BitbucketStrategyOfMergeStyle returns the Bitbucket merge strategy ID of a merge style, false for a style Bitbucket
// has no strategy for (manually-merged, rebase-update-only).
func BitbucketStrategyOfMergeStyle(style repo_model.MergeStyle) (string, bool) {
	for _, s := range bitbucketStrategies {
		if s.Style != "" && s.Style == style {
			return s.ID, true
		}
	}
	return "", false
}
