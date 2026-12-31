// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"slices"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/modules/timeutil"

	"xorm.io/builder"
)

// ActionEnvironmentAddition is what a repository adds to an organization environment it inherits. Every rule only makes
// the environment stricter for the repository's jobs (WithRepoAddition): more reviewers (one approval from the
// organization's list and one from the repository's), a longer wait timer (the longer one counts), narrower refs (a
// ref must match the organization's rule and one of these patterns) and more runner labels. The repository's own
// secrets and variables of the environment (owner_id 0, repo_id, environment_id of the organization environment) hang
// off it: their writers lock this row (secret_model.LockEnvironment).
type ActionEnvironmentAddition struct {
	ID               int64
	EnvironmentID    int64                   `xorm:"UNIQUE(environment_repo) NOT NULL"`
	RepoID           int64                   `xorm:"UNIQUE(environment_repo) INDEX NOT NULL"`
	RefPatterns      []EnvironmentRefPattern `xorm:"JSON TEXT"` // empty = no narrowing
	WaitTimerMinutes int                     `xorm:"NOT NULL DEFAULT 0"`
	RunnerLabels     []string                `xorm:"JSON TEXT"`
	ReviewsRequired  bool                    `xorm:"NOT NULL DEFAULT false"` // set by an edit of its reviewers only, as for an environment
	Created          timeutil.TimeStamp      `xorm:"created"`
	Updated          timeutil.TimeStamp      `xorm:"updated"`
}

func init() {
	db.RegisterModel(new(ActionEnvironmentAddition))
}

// rules is the addition as the rules of an environment, to validate and match them as an environment's.
func (a *ActionEnvironmentAddition) rules() *ActionEnvironment {
	e := &ActionEnvironment{Name: "addition", RefPatterns: a.RefPatterns, WaitTimerMinutes: a.WaitTimerMinutes, RunnerLabels: a.RunnerLabels}
	if len(a.RefPatterns) > 0 {
		e.RefPolicy = EnvironmentRefPatterns
	}
	return e
}

// Normalize validates the rules of the addition as those of an environment and removes empty slices.
func (a *ActionEnvironmentAddition) Normalize() error {
	e := a.rules()
	if err := e.Normalize(); err != nil {
		return err
	}
	a.RefPatterns, a.RunnerLabels = e.RefPatterns, e.RunnerLabels
	return nil
}

// AllowsRef reports if the addition lets ref deploy: it has no patterns, or one matches (as EnvironmentRefPatterns).
func (a *ActionEnvironmentAddition) AllowsRef(ref string) bool {
	return a == nil || len(a.RefPatterns) == 0 || a.rules().AllowsRef(ref)
}

// HasRules tells if the addition makes the environment stricter at all.
func (a *ActionEnvironmentAddition) HasRules() bool {
	return a != nil && (a.ReviewsRequired || len(a.RefPatterns) > 0 || a.WaitTimerMinutes > 0 || len(a.RunnerLabels) > 0)
}

func (a *ActionEnvironmentAddition) auditData() map[string]any {
	patterns := make([]string, len(a.RefPatterns))
	for i, p := range a.RefPatterns {
		patterns[i] = p.Type + ":" + p.Pattern
	}
	return map[string]any{
		"addition": true, "ref_patterns": patterns, "wait_timer_minutes": a.WaitTimerMinutes,
		"runner_labels": a.RunnerLabels, "reviews_required": a.ReviewsRequired,
	}
}

// recordAddition records a change of the addition under the repository's scope.
func recordAddition(ctx context.Context, action string, env *ActionEnvironment, repoID int64, data map[string]any) error {
	data["name"] = env.Name
	return repo_model.RecordScoped(ctx, audit_model.LevelActions{Repo: action}, 0, 0, repoID, audit_model.Event{
		TargetType: "actions_environment", TargetID: env.ID, TargetName: env.Name, Data: data,
	})
}

// GetEnvironmentAddition returns what the repository adds to the organization environment, nil if nothing.
func GetEnvironmentAddition(ctx context.Context, environmentID, repoID int64) (*ActionEnvironmentAddition, error) {
	a := new(ActionEnvironmentAddition)
	has, err := db.GetEngine(ctx).Where("environment_id = ? AND repo_id = ?", environmentID, repoID).Get(a)
	if err != nil || !has {
		return nil, err
	}
	return a, nil
}

// FindEnvironmentAdditions returns what the repository adds to each of the environments, by environment ID.
func FindEnvironmentAdditions(ctx context.Context, repoID int64, environmentIDs []int64) (map[int64]*ActionEnvironmentAddition, error) {
	out := map[int64]*ActionEnvironmentAddition{}
	if len(environmentIDs) == 0 {
		return out, nil
	}
	var rows []*ActionEnvironmentAddition
	err := db.GetEngine(ctx).Where("repo_id = ?", repoID).In("environment_id", environmentIDs).Find(&rows)
	for _, a := range rows {
		out[a.EnvironmentID] = a
	}
	return out, err
}

// FindAdditionReviewers lists the reviewers the addition adds, users first.
func FindAdditionReviewers(ctx context.Context, additionID int64) ([]*ActionEnvironmentReviewer, error) {
	var reviewers []*ActionEnvironmentReviewer
	return reviewers, db.GetEngine(ctx).Where("addition_id = ? AND addition_id <> 0", additionID).OrderBy("team_id, user_id").Find(&reviewers)
}

// FindReviewersOfAdditions returns the reviewers of the additions by addition ID, users first, in one query.
func FindReviewersOfAdditions(ctx context.Context, additionIDs []int64) (map[int64][]*ActionEnvironmentReviewer, error) {
	out := map[int64][]*ActionEnvironmentReviewer{}
	if len(additionIDs) == 0 {
		return out, nil
	}
	var rows []*ActionEnvironmentReviewer
	if err := db.GetEngine(ctx).In("addition_id", additionIDs).And("addition_id <> 0").OrderBy("addition_id, team_id, user_id").Find(&rows); err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.AdditionID] = append(out[r.AdditionID], r)
	}
	return out, nil
}

// WithRepoAddition returns env as it applies to the jobs of the repository: an organization environment with what the
// repository adds to it (a copy, with Addition set), any other environment as it is. It is the one place that merges
// the two levels, and only ever makes the rules stricter: the longer wait timer, the union of the runner labels, and
// reviews required if either level requires them (RequiredReviewLists); the ref patterns of the addition are checked by
// Addition.AllowsRef next to the environment's own rule.
func WithRepoAddition(ctx context.Context, env *ActionEnvironment, repoID int64) (*ActionEnvironment, error) {
	if env == nil || env.RepoID != 0 {
		return env, nil
	}
	a, err := GetEnvironmentAddition(ctx, env.ID, repoID)
	if err != nil || a == nil {
		return env, err
	}
	return env.WithAddition(a), nil
}

// WithAddition is WithRepoAddition with the addition a already loaded: a merged copy of the organization environment e.
func (e *ActionEnvironment) WithAddition(a *ActionEnvironmentAddition) *ActionEnvironment {
	c := *e
	c.Addition, c.ownReviewsRequired = a, e.ReviewsRequired
	c.WaitTimerMinutes = max(e.WaitTimerMinutes, a.WaitTimerMinutes)
	c.RunnerLabels = slices.Clone(e.RunnerLabels)
	for _, l := range a.RunnerLabels {
		if !slices.Contains(c.RunnerLabels, l) {
			c.RunnerLabels = append(c.RunnerLabels, l)
		}
	}
	c.ReviewsRequired = e.ReviewsRequired || a.ReviewsRequired
	return &c
}

// RequiredReviewLists tells which lists of reviewers a deployment needs an approval from: the environment's own, and,
// for an environment merged by WithRepoAddition, the repository's.
func (e *ActionEnvironment) RequiredReviewLists() (own, repo bool) {
	if e.Addition == nil {
		return e.ReviewsRequired, false
	}
	return e.ownReviewsRequired, e.Addition.ReviewsRequired
}

// lockOrgEnvironment takes the row lock of the organization environment (LockEnvironment: a no-op UPDATE, so its
// update time stays and the deployments of other repositories aren't decided again); ErrEnvironmentNotFound if it is
// gone. A change of the addition moves the addition's own update time, which makes only the deployments of its
// repository stale (staleDeployment).
func lockOrgEnvironment(ctx context.Context, env *ActionEnvironment) error {
	return LockEnvironment(ctx, env.OwnerID, 0, env.ID)
}

// SaveEnvironmentAddition validates and saves what the repository adds to the organization environment env, which must
// apply to it, with reviewers as the whole list of its reviewers (users with access to the repository, teams of the
// organization: the caller checks them, as for an environment), and records the change under the repository. Reviews
// are required when the list is not empty. Only the doer's own act changes it (audit_model.ErrNotOwnAct otherwise).
func SaveEnvironmentAddition(ctx context.Context, env *ActionEnvironment, repoID int64, a *ActionEnvironmentAddition, reviewers []ActionEnvironmentReviewer) error {
	if err := audit_model.CheckOwnAct(ctx); err != nil {
		return err
	}
	if err := a.Normalize(); err != nil {
		return err
	}
	keys, err := reviewerListKeys(reviewers)
	if err != nil {
		return err
	}
	a.EnvironmentID, a.RepoID, a.ReviewsRequired = env.ID, repoID, len(keys) > 0
	return db.WithTx(ctx, func(ctx context.Context) error {
		stored, err := lockAddition(ctx, env, repoID)
		if err != nil {
			return err
		}
		var before []*ActionEnvironmentReviewer
		old := map[string]any{}
		if stored != nil {
			if before, err = FindAdditionReviewers(ctx, stored.ID); err != nil {
				return err
			}
			old = stored.auditData()
			a.ID = stored.ID
		}
		now := a.auditData()
		old["reviewers"], now["reviewers"] = reviewerKeys(before), keys
		changes := audit_model.Changes(old, now)
		if stored != nil && changes == nil {
			return nil
		}
		if changes == nil {
			changes = now
		}
		changes["addition"] = true
		if err := recordAddition(ctx, "repo.actions_env.updated", env, repoID, changes); err != nil {
			return err
		}
		if stored == nil {
			if err := db.Insert(ctx, a); err != nil {
				return err
			}
		} else if _, err := db.GetEngine(ctx).ID(a.ID).Cols("ref_patterns", "wait_timer_minutes", "runner_labels", "reviews_required").Update(a); err != nil {
			return err
		}
		if slices.Equal(reviewerKeys(before), keys) {
			return nil
		}
		if _, err := db.GetEngine(ctx).Where("addition_id = ? AND addition_id <> 0", a.ID).Delete(new(ActionEnvironmentReviewer)); err != nil {
			return err
		}
		return insertReviewers(ctx, env, a.ID, reviewers)
	})
}

// lockAddition locks the organization environment (lockOrgEnvironment), checks that it still applies to the
// repository, and returns the stored addition, nil if none. Call it in the transaction of a write.
func lockAddition(ctx context.Context, env *ActionEnvironment, repoID int64) (*ActionEnvironmentAddition, error) {
	if env.RepoID != 0 {
		return nil, ErrEnvironmentNotFound
	}
	if err := lockOrgEnvironment(ctx, env); err != nil {
		return nil, err
	}
	if _, err := GetEnvironmentOfRepo(ctx, repoID, env.ID); err != nil {
		return nil, err
	}
	return GetEnvironmentAddition(ctx, env.ID, repoID)
}

// EnsureEnvironmentAddition makes sure the repository has an addition (without rules) to the organization environment
// env, so that it can hold the repository's own secrets and variables of it. It records nothing: an empty addition
// changes no rule, and the values record themselves.
func EnsureEnvironmentAddition(ctx context.Context, env *ActionEnvironment, repoID int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		stored, err := lockAddition(ctx, env, repoID)
		if err != nil || stored != nil {
			return err
		}
		a := &ActionEnvironmentAddition{EnvironmentID: env.ID, RepoID: repoID}
		if err := a.Normalize(); err != nil {
			return err
		}
		return db.Insert(ctx, a)
	})
}

// DeleteEnvironmentAddition removes what the repository adds to the organization environment, with its reviewers and
// the repository's secrets and variables of it, and records it. Only the doer's own act does it.
func DeleteEnvironmentAddition(ctx context.Context, env *ActionEnvironment, repoID int64) error {
	if err := audit_model.CheckOwnAct(ctx); err != nil {
		return err
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		stored, err := lockAddition(ctx, env, repoID)
		if err != nil || stored == nil {
			return err
		}
		if err := removeAddition(ctx, env, stored); err != nil {
			return err
		}
		// no addition row is left whose update time could mark the repository's waiting deployments stale, so move
		// the environment's (every repository's are decided again, as after an edit of the environment): a failed
		// pass after the commit is then caught by StartDueDeployments
		_, err = db.GetEngine(ctx).Exec("UPDATE action_environment SET updated = ? WHERE id = ?", timeutil.TimeStampNow(), env.ID)
		return err
	})
}

// removeUncoveredAdditions removes, with their reviewers, secrets and variables, the additions to the organization
// environment env (as just saved, in the caller's transaction after its lock) of the repositories it no longer
// applies to, and records each under its repository: a repository selected again later starts with none.
func removeUncoveredAdditions(ctx context.Context, env *ActionEnvironment) error {
	if env.RepoID != 0 || env.AllRepos {
		return nil
	}
	var cond builder.Cond = builder.Eq{"environment_id": env.ID}
	if len(env.RepoIDs) > 0 {
		cond = cond.And(builder.NotIn("repo_id", env.RepoIDs))
	}
	var rows []*ActionEnvironmentAddition
	if err := db.GetEngine(ctx).Where(cond).OrderBy("id").Find(&rows); err != nil {
		return err
	}
	for _, a := range rows {
		if err := removeAddition(ctx, env, a); err != nil {
			return err
		}
	}
	return nil
}

// removeAddition deletes the stored addition a to env with its reviewers and the repository's secrets and variables
// of it, and records that under the repository, in the caller's transaction after the lock of env.
func removeAddition(ctx context.Context, env *ActionEnvironment, a *ActionEnvironmentAddition) error {
	reviewers, err := FindAdditionReviewers(ctx, a.ID)
	if err != nil {
		return err
	}
	secrets, variables, err := deleteAdditions(ctx, builder.Eq{"id": a.ID})
	if err != nil {
		return err
	}
	data := a.auditData()
	data["reviewers"] = reviewerKeys(reviewers)
	data["counts"] = map[string]int64{"secrets": secrets, "variables": variables}
	return recordAddition(ctx, "repo.actions_env.deleted", env, a.RepoID, data)
}

// DeleteEnvironmentAdditions removes the additions that cond selects (on action_environment_addition: of a repository
// that is deleted or transferred, of an organization environment that is deleted) with their reviewers and the
// repository secrets and variables of them, in the caller's transaction, and returns how many secrets and variables
// went. It records nothing: the deletion that calls it records itself.
func DeleteEnvironmentAdditions(ctx context.Context, cond builder.Cond) (secrets, variables int64, err error) {
	return deleteAdditions(ctx, cond)
}

func deleteAdditions(ctx context.Context, cond builder.Cond) (secrets, variables int64, err error) {
	var rows []*ActionEnvironmentAddition
	if err := db.GetEngine(ctx).Where(cond).Find(&rows); err != nil || len(rows) == 0 {
		return 0, 0, err
	}
	e := db.GetEngine(ctx)
	ids := make([]int64, len(rows))
	for i, a := range rows {
		ids[i] = a.ID
	}
	// the addition rows first: a writer of the repository's secrets and variables locks its row
	// (secret_model.LockEnvironment), so one that came first has committed by now and its value is deleted below, and
	// one that comes later finds no row
	if _, err := e.In("id", ids).Delete(new(ActionEnvironmentAddition)); err != nil {
		return 0, 0, err
	}
	if _, err := e.In("addition_id", ids).Delete(new(ActionEnvironmentReviewer)); err != nil {
		return 0, 0, err
	}
	for _, a := range rows {
		values := builder.Eq{"owner_id": 0, "repo_id": a.RepoID, "environment_id": a.EnvironmentID}
		n, err := e.Table("secret").Where(values).Delete()
		if err != nil {
			return 0, 0, err
		}
		m, err := e.Table("action_variable").Where(values).Delete()
		if err != nil {
			return 0, 0, err
		}
		secrets, variables = secrets+n, variables+m
	}
	if secrets > 0 { // a secret reference among them may have been ticked
		if err := secret_model.DeleteTicksWithoutSecret(ctx); err != nil {
			return 0, 0, err
		}
	}
	return secrets, variables, nil
}
