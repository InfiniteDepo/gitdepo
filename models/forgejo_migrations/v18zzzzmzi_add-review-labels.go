// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"forgejo.org/modules/timeutil"

	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add review labels, their votes and review label requirements of branch rules",
		Upgrade:     addReviewLabels,
	})
}

type v18zzzzmziReviewLabelVoters struct {
	Value   int     `json:"value"`
	UserIDs []int64 `json:"user_ids"`
	TeamIDs []int64 `json:"team_ids"`
}

type v18zzzzmziReviewLabel struct {
	ID          int64                         `xorm:"pk autoincr"`
	OwnerID     int64                         `xorm:"UNIQUE(s) NOT NULL DEFAULT 0"`
	RepoID      int64                         `xorm:"UNIQUE(s) NOT NULL DEFAULT 0"`
	LowerName   string                        `xorm:"VARCHAR(255) UNIQUE(s) NOT NULL"`
	Name        string                        `xorm:"VARCHAR(255) NOT NULL"`
	MinValue    int                           `xorm:"NOT NULL DEFAULT 0"`
	MaxValue    int                           `xorm:"NOT NULL DEFAULT 1"`
	Veto        bool                          `xorm:"NOT NULL DEFAULT false"`
	ResetOnPush bool                          `xorm:"NOT NULL DEFAULT false"`
	Voters      []v18zzzzmziReviewLabelVoters `xorm:"JSON TEXT"`
	CreatedUnix timeutil.TimeStamp            `xorm:"created"`
	UpdatedUnix timeutil.TimeStamp            `xorm:"updated"`
}

func (v18zzzzmziReviewLabel) TableName() string {
	return "review_label"
}

type v18zzzzmziReviewLabelVote struct {
	ID          int64              `xorm:"pk autoincr"`
	IssueID     int64              `xorm:"INDEX NOT NULL"`
	ReviewID    int64              `xorm:"INDEX NOT NULL"`
	LabelID     int64              `xorm:"INDEX NOT NULL"`
	VoterID     int64              `xorm:"NOT NULL"`
	Value       int                `xorm:"NOT NULL"`
	CommitID    string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"`
	Dismissed   bool               `xorm:"NOT NULL DEFAULT false"`
	Stale       bool               `xorm:"NOT NULL DEFAULT false"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
}

func (v18zzzzmziReviewLabelVote) TableName() string {
	return "review_label_vote"
}

type v18zzzzmziReviewLabelRequirement struct {
	Label        string `json:"label"`
	MinValue     int    `json:"min_value"`
	PathPatterns string `json:"path_patterns,omitempty"`
}

type v18zzzzmziProtectedBranch struct {
	ReviewLabelRequirements []v18zzzzmziReviewLabelRequirement `xorm:"JSON TEXT"`
}

func (v18zzzzmziProtectedBranch) TableName() string {
	return "protected_branch"
}

func addReviewLabels(x *xorm.Engine) error {
	if err := x.Sync(new(v18zzzzmziReviewLabel), new(v18zzzzmziReviewLabelVote)); err != nil {
		return err
	}
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true, IgnoreConstrains: true}, new(v18zzzzmziProtectedBranch))
	return err
}
