// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package structs

// ReviewLabel is a label reviewers vote on with a value when they submit a review, e.g. Verified from -1 to +1
type ReviewLabel struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	// MinValue is 0 or below, down to -10; MaxValue is 1 to 10
	MinValue int `json:"min_value"`
	MaxValue int `json:"max_value"`
	// Veto makes a vote of MinValue (below 0) block every requirement of the label
	Veto bool `json:"veto"`
	// ResetOnPush counts a vote only while the head of the pull request is the commit it was given for
	ResetOnPush bool `json:"reset_on_push"`
	// Voters are who may vote a value; a value without an entry may be voted by users with write access to the code
	Voters []*ReviewLabelVoters `json:"voters"`
	// Organization is true for a label of the organization, which applies to all its repositories
	Organization bool `json:"organization"`
}

// ReviewLabelVoters are the users and teams that may vote a value on a review label
type ReviewLabelVoters struct {
	Value     int      `json:"value"`
	Usernames []string `json:"usernames"`
	// Teams of the organization
	Teams []string `json:"teams"`
}

// ReviewLabelOption options to create or replace a review label
type ReviewLabelOption struct {
	// required: true
	Name        string               `json:"name" binding:"Required"`
	MinValue    int                  `json:"min_value"`
	MaxValue    int                  `json:"max_value"`
	Veto        bool                 `json:"veto"`
	ResetOnPush bool                 `json:"reset_on_push"`
	Voters      []*ReviewLabelVoters `json:"voters"`
}

// ReviewLabelVote is a vote on a review label given with a review; value 0 takes an earlier vote back
type ReviewLabelVote struct {
	Label string `json:"label"`
	Value int    `json:"value"`
}

// ReviewLabelRequirement is a requirement of a branch protection on a review label: it needs a counted vote of at
// least MinValue and no veto
type ReviewLabelRequirement struct {
	// Label is the name of a review label of the repository or its organization
	Label string `json:"label"`
	// MinValue is 0 (only no veto) to 10
	MinValue int `json:"min_value"`
	// PathPatterns are globs separated by semicolons; the requirement applies only if the pull request changes a
	// matching file. Empty applies to every pull request.
	PathPatterns string `json:"path_patterns"`
}
