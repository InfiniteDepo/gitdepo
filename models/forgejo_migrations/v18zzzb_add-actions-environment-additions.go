// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package forgejo_migrations

import (
	"code.forgejo.org/xorm/xorm"
)

func init() {
	registerMigration(&Migration{
		Description: "add what a repository adds to an organization Actions environment it inherits",
		Upgrade:     addActionsEnvironmentAdditions,
	})
}

type v18zzzbActionEnvironmentAddition struct {
	ID               int64  `xorm:"pk autoincr"`
	EnvironmentID    int64  `xorm:"UNIQUE(environment_repo) NOT NULL"`
	RepoID           int64  `xorm:"UNIQUE(environment_repo) INDEX NOT NULL"`
	RefPatterns      string `xorm:"TEXT"`
	WaitTimerMinutes int    `xorm:"NOT NULL DEFAULT 0"`
	RunnerLabels     string `xorm:"TEXT"`
	ReviewsRequired  bool   `xorm:"NOT NULL DEFAULT false"`
	Created          int64  `xorm:"created"`
	Updated          int64  `xorm:"updated"`
}

func (v18zzzbActionEnvironmentAddition) TableName() string {
	return "action_environment_addition"
}

type v18zzzbActionEnvironmentReviewer struct {
	ID            int64 `xorm:"pk autoincr"`
	EnvironmentID int64 `xorm:"INDEX UNIQUE(environment_user_team) NOT NULL DEFAULT 0"`
	UserID        int64 `xorm:"UNIQUE(environment_user_team) NOT NULL DEFAULT 0"`
	TeamID        int64 `xorm:"INDEX UNIQUE(environment_user_team) NOT NULL DEFAULT 0"`
	AdditionID    int64 `xorm:"INDEX UNIQUE(environment_user_team) NOT NULL DEFAULT 0"`
}

func (v18zzzbActionEnvironmentReviewer) TableName() string {
	return "action_environment_reviewer"
}

type v18zzzbActionDeployment struct {
	PartialReviewedBy int64 `xorm:"NOT NULL DEFAULT 0"`
}

func (v18zzzbActionDeployment) TableName() string {
	return "action_deployment"
}

func addActionsEnvironmentAdditions(x *xorm.Engine) error {
	// a reviewer is unique per environment or addition: recreate the index with addition_id
	if err := dropIndexIfExists(x, "action_environment_reviewer", "UQE_action_environment_reviewer_environment_user_team"); err != nil {
		return err
	}
	_, err := x.SyncWithOptions(xorm.SyncOptions{IgnoreDropIndices: true},
		new(v18zzzbActionEnvironmentAddition), new(v18zzzbActionEnvironmentReviewer), new(v18zzzbActionDeployment))
	return err
}
