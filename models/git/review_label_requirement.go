// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"fmt"
	"strings"

	"forgejo.org/modules/util"
)

// MaxReviewLabelRequirements is the number of review label requirements a protected branch rule can have.
const MaxReviewLabelRequirements = 20

// ReviewLabelRequirement is a submit requirement of a protected branch rule: the review label named Label (of the
// repository or its organization) needs a counted vote of at least MinValue and no veto; MinValue 0 only forbids a
// veto. A label that doesn't exist fails the requirement.
type ReviewLabelRequirement struct {
	Label    string `json:"label"`
	MinValue int    `json:"min_value"`
	// PathPatterns limits the requirement to pull requests that change a matching file, like
	// ApprovalRule.PathPatterns.
	PathPatterns string `json:"path_patterns,omitempty"`
}

// AppliesTo returns whether the requirement applies to a pull request changing the files; it does when that can't be
// decided (see ApprovalRule.AppliesTo).
func (r ReviewLabelRequirement) AppliesTo(budget *PathMatchBudget, changedFiles []string) bool {
	return (&ApprovalRule{PathPatterns: r.PathPatterns}).AppliesTo(budget, changedFiles)
}

func (r ReviewLabelRequirement) String() string {
	s := fmt.Sprintf("%s>=%d", r.Label, r.MinValue)
	if r.PathPatterns != "" {
		s += ":" + r.PathPatterns
	}
	return s
}

// ValidateReviewLabelRequirements checks and trims the requirements of a protected branch rule.
func ValidateReviewLabelRequirements(reqs []ReviewLabelRequirement) error {
	if len(reqs) > MaxReviewLabelRequirements {
		return util.NewInvalidArgumentErrorf("at most %d review label requirements are allowed", MaxReviewLabelRequirements)
	}
	seen := make(map[string]bool, len(reqs))
	for i := range reqs {
		r := &reqs[i]
		r.Label, r.PathPatterns = strings.TrimSpace(r.Label), strings.TrimSpace(r.PathPatterns)
		switch {
		case !ValidReviewLabelName(r.Label):
			return util.NewInvalidArgumentErrorf("a review label requirement needs a label name of at most 255 bytes without control or formatting characters")
		case seen[strings.ToLower(r.Label)]:
			return util.NewInvalidArgumentErrorf("review label %q is required twice", r.Label)
		case r.MinValue < 0 || r.MinValue > MaxReviewLabelValue:
			return util.NewInvalidArgumentErrorf("review label requirement %q needs a minimum value from 0 to %d", r.Label, MaxReviewLabelValue)
		}
		seen[strings.ToLower(r.Label)] = true
		if err := validatePathPatterns("review label requirement", r.Label, r.PathPatterns); err != nil {
			return err
		}
	}
	return nil
}

// ValidReviewLabelName reports whether name can name a review label: not empty, without control, bidirectional or
// zero-width characters, and at most 255 bytes also in lower case (labels are compared by it).
func ValidReviewLabelName(name string) bool {
	return name != "" && len(name) <= 255 && len(strings.ToLower(name)) <= 255 && util.StripFormatting(util.StripControl(name)) == name
}

// MaxReviewLabelValue bounds the values of a review label: from -MaxReviewLabelValue to MaxReviewLabelValue.
const MaxReviewLabelValue = 10
