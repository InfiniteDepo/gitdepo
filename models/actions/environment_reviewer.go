// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"
	"fmt"
	"slices"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// MaxEnvironmentReviewers is how many users and teams an environment can list.
const MaxEnvironmentReviewers = 6

// ActionEnvironmentReviewer is one required reviewer of an environment: a user, or a team of the organization that
// owns the environment or its repository. Exactly one of UserID and TeamID is set. A reviewer that a repository adds
// to an organization environment (ActionEnvironmentAddition) has AdditionID set and EnvironmentID 0, so no reader of
// the environment's own list sees it. Who may review is decided when somebody reviews, not
// here: a team member is read at that time.
type ActionEnvironmentReviewer struct {
	ID            int64
	EnvironmentID int64 `xorm:"INDEX UNIQUE(environment_user_team) NOT NULL DEFAULT 0"`
	UserID        int64 `xorm:"UNIQUE(environment_user_team) NOT NULL DEFAULT 0"`
	TeamID        int64 `xorm:"INDEX UNIQUE(environment_user_team) NOT NULL DEFAULT 0"`
	AdditionID    int64 `xorm:"INDEX UNIQUE(environment_user_team) NOT NULL DEFAULT 0"`
}

func init() {
	db.RegisterModel(new(ActionEnvironmentReviewer))
}

// Key is how the audit log names the reviewer: "user:<id>" or "team:<id>".
func (r *ActionEnvironmentReviewer) Key() string {
	if r.TeamID > 0 {
		return fmt.Sprintf("team:%d", r.TeamID)
	}
	return fmt.Sprintf("user:%d", r.UserID)
}

// reviewerKeys returns the sorted keys of the reviewers.
func reviewerKeys(reviewers []*ActionEnvironmentReviewer) []string {
	keys := make([]string, 0, len(reviewers))
	for _, r := range reviewers {
		keys = append(keys, r.Key())
	}
	slices.Sort(keys)
	return keys
}

// FindEnvironmentReviewers lists the reviewers of the environment, users first.
func FindEnvironmentReviewers(ctx context.Context, environmentID int64) ([]*ActionEnvironmentReviewer, error) {
	var reviewers []*ActionEnvironmentReviewer
	return reviewers, db.GetEngine(ctx).Where("environment_id = ?", environmentID).OrderBy("team_id, user_id").Find(&reviewers)
}

// reviewerListKeys checks the shape of a list of reviewers (at most MaxEnvironmentReviewers, each a user or a team,
// none twice) and returns their sorted keys.
func reviewerListKeys(reviewers []ActionEnvironmentReviewer) ([]string, error) {
	if len(reviewers) > MaxEnvironmentReviewers {
		return nil, util.NewInvalidArgumentErrorf("too many reviewers")
	}
	keys := make([]string, 0, len(reviewers))
	for _, r := range reviewers {
		if (r.UserID > 0) == (r.TeamID > 0) || r.UserID < 0 || r.TeamID < 0 {
			return nil, util.NewInvalidArgumentErrorf("a reviewer is a user or a team")
		}
		if slices.Contains(keys, r.Key()) {
			return nil, util.NewInvalidArgumentErrorf("a reviewer is listed once")
		}
		keys = append(keys, r.Key())
	}
	slices.Sort(keys)
	return keys, nil
}

// insertReviewers inserts the reviewers of the environment, in the caller's transaction after the environment's lock,
// which the deletion of a user or team and a transfer take to remove their rows: a user or team that is gone by now,
// or a team of another organization than the environment's (or its repository's owner), is an invalid argument, so
// no row is left that nobody can be.
// With additionID they are the reviewers of that addition of a repository to the organization environment env.
func insertReviewers(ctx context.Context, env *ActionEnvironment, additionID int64, reviewers []ActionEnvironmentReviewer) error {
	var userIDs, teamIDs []int64
	for _, r := range reviewers {
		if r.TeamID > 0 {
			teamIDs = append(teamIDs, r.TeamID)
		} else {
			userIDs = append(userIDs, r.UserID)
		}
	}
	users, teams := int64(0), int64(0)
	var err error
	if len(userIDs) > 0 {
		if users, err = db.GetEngine(ctx).Table("user").In("id", userIDs).Count(); err != nil {
			return err
		}
	}
	if len(teamIDs) > 0 {
		org := builder.Expr("org_id = (SELECT owner_id FROM repository WHERE id = ?)", env.RepoID)
		if env.RepoID == 0 {
			org = builder.Expr("org_id = ?", env.OwnerID)
		}
		if teams, err = db.GetEngine(ctx).Table("team").In("id", teamIDs).And(org).Count(); err != nil {
			return err
		}
	}
	if users != int64(len(userIDs)) || teams != int64(len(teamIDs)) {
		return util.NewInvalidArgumentErrorf("unknown reviewer")
	}
	for _, r := range reviewers {
		row := &ActionEnvironmentReviewer{EnvironmentID: env.ID, UserID: r.UserID, TeamID: r.TeamID}
		if additionID != 0 {
			row.EnvironmentID, row.AdditionID = 0, additionID
		}
		if err := db.Insert(ctx, row); err != nil {
			return err
		}
	}
	return nil
}

// FindReviewersOfEnvironments returns the reviewers of the environments by environment ID, users first.
func FindReviewersOfEnvironments(ctx context.Context, environmentIDs []int64) (map[int64][]*ActionEnvironmentReviewer, error) {
	var rows []*ActionEnvironmentReviewer
	if err := db.GetEngine(ctx).In("environment_id", environmentIDs).OrderBy("environment_id, team_id, user_id").Find(&rows); err != nil {
		return nil, err
	}
	out := make(map[int64][]*ActionEnvironmentReviewer, len(environmentIDs))
	for _, r := range rows {
		out[r.EnvironmentID] = append(out[r.EnvironmentID], r)
	}
	return out, nil
}

// RemoveReviewers removes the reviewer rows that cond selects (UserReviewerCond and TeamReviewerCond for a deleted
// user or team, ForeignTeamReviewerCond after a transfer) and records one change of rules per environment, and per
// repository addition under the repository (ActionEnvironmentAddition), in the caller's transaction. It does not clear
// ReviewsRequired: an environment or addition that lost all its reviewers this way holds its deployments until
// someone edits its rules.
func RemoveReviewers(ctx context.Context, cond builder.Cond) error {
	var rows []*ActionEnvironmentReviewer
	find := func() error {
		rows = rows[:0]
		return db.GetEngine(ctx).Where(cond).OrderBy("environment_id, addition_id, id").Find(&rows)
	}
	if err := find(); err != nil {
		return err
	}
	// the list a row belongs to: an environment's own, or a repository's addition to an organization environment
	type list struct{ envID, additionID int64 }
	additions := map[int64]*ActionEnvironmentAddition{}
	envOf := func(r *ActionEnvironmentReviewer) (list, error) {
		if r.AdditionID == 0 {
			return list{r.EnvironmentID, 0}, nil
		}
		a, ok := additions[r.AdditionID]
		if !ok {
			a = new(ActionEnvironmentAddition)
			has, err := db.GetEngine(ctx).ID(r.AdditionID).Get(a)
			if err != nil {
				return list{}, err
			} else if !has {
				a = nil
			}
			additions[r.AdditionID] = a
		}
		if a == nil {
			return list{0, r.AdditionID}, nil
		}
		return list{a.EnvironmentID, r.AdditionID}, nil
	}
	// like every write of the reviewers: lock each environment (in ascending order; an addition is locked through its
	// organization environment), then read the rows again, so an edit that committed first isn't recorded as a removal
	// that didn't happen
	var lockIDs []int64
	for _, r := range rows {
		l, err := envOf(r)
		if err != nil {
			return err
		}
		if l.envID != 0 && !slices.Contains(lockIDs, l.envID) {
			lockIDs = append(lockIDs, l.envID)
		}
	}
	slices.Sort(lockIDs)
	for _, id := range lockIDs {
		if env, has, err := db.GetByID[ActionEnvironment](ctx, id); err != nil {
			return err
		} else if has {
			if err := LockEnvironment(ctx, env.OwnerID, env.RepoID, env.ID); err != nil && !errors.Is(err, ErrEnvironmentNotFound) {
				return err
			}
		}
	}
	if len(lockIDs) > 0 {
		clear(additions)
		if err := find(); err != nil {
			return err
		}
	}
	byList := map[list][]*ActionEnvironmentReviewer{}
	var order []list
	for _, r := range rows {
		l, err := envOf(r)
		if err != nil {
			return err
		}
		if _, ok := byList[l]; !ok {
			order = append(order, l)
		}
		byList[l] = append(byList[l], r)
	}
	for _, l := range order {
		env, has, err := db.GetByID[ActionEnvironment](ctx, l.envID)
		if err != nil {
			return err
		}
		removed := map[string]any{"reviewers_removed": reviewerKeys(byList[l])}
		switch {
		case !has:
		case l.additionID == 0:
			err = recordEnvironment(ctx, audit_model.LevelActions{Repo: "repo.actions_env.updated", Org: "org.actions_env.updated"}, env, removed)
		default:
			removed["addition"] = true
			err = recordAddition(ctx, "repo.actions_env.updated", env, additions[l.additionID].RepoID, removed)
		}
		if err != nil {
			return err
		}
		ids := make([]int64, 0, len(byList[l]))
		for _, r := range byList[l] {
			ids = append(ids, r.ID)
		}
		if _, err := db.GetEngine(ctx).In("id", ids).Delete(new(ActionEnvironmentReviewer)); err != nil {
			return err
		}
	}
	return nil
}

// UserReviewerCond selects the rows of a user, TeamReviewerCond those of a team.
func UserReviewerCond(userID int64) builder.Cond { return builder.Eq{"user_id": userID} }
func TeamReviewerCond(teamID int64) builder.Cond { return builder.Eq{"team_id": teamID} }

// ForeignTeamReviewerCond selects the team rows of the repository's environments whose team does not belong to the
// organization ownerID.
func ForeignTeamReviewerCond(repoID, ownerID int64) builder.Cond {
	return builder.And(
		builder.Gt{"team_id": 0},
		builder.In("environment_id", builder.Select("id").From("action_environment").Where(builder.Eq{"repo_id": repoID})),
		builder.NotIn("team_id", builder.Select("id").From("team").Where(builder.Eq{"org_id": ownerID})),
	)
}
