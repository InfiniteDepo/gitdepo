// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"context"
	"errors"
	"maps"
	"slices"

	actions_model "forgejo.org/models/actions"
	"forgejo.org/models/db"
	org_model "forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/container"
	"forgejo.org/modules/log"
	"forgejo.org/modules/util"
	"forgejo.org/services/accessreport"

	"xorm.io/builder"
)

// Refusals of a list of reviewers. ErrUnknownReviewer is the one answer for a reviewer that is missing, hidden from
// the doer or of the wrong type, and ErrReviewerNotMember for a user without a membership path to the repository
// whatever their account, so the list is no way to learn about accounts.
var (
	ErrUnknownReviewer   = util.NewInvalidArgumentErrorf("unknown reviewer")
	ErrReviewerNotMember = util.NewInvalidArgumentErrorf("a reviewer is the owner, a member of a team of the repository or a collaborator, or of the organization for its environment")
	ErrTooManyReviewers  = util.NewInvalidArgumentErrorf("too many reviewers")
	ErrReviewerTwice     = util.NewInvalidArgumentErrorf("a reviewer is listed once")
)

// SaveEnvironment saves the rules of e with the users and teams as its required reviewers (at most
// actions_model.MaxEnvironmentReviewers together) in one transaction, and reports if it created it. With e.ID 0 it
// creates the environment of the repository (e.RepoID) or the organization (e.OwnerID) named e.Name, or, when that
// name exists ignoring case, updates that one (keeping its name). A user is an individual account the doer can see; a
// team belongs to the organization (that owns the repository), no other. The rules are the break-glass of a review, so only the doer's own act changes them
// (audit_model.ErrNotOwnAct otherwise). After an update the jobs that wait for the environment are decided again by
// the new rules.
func SaveEnvironment(ctx context.Context, doer *user_model.User, e *actions_model.ActionEnvironment, userIDs, teamIDs []int64) (bool, error) {
	reviewers, err := environmentReviewers(ctx, doer, e, userIDs, teamIDs)
	if err != nil {
		return false, err
	}
	if e.ID == 0 {
		stored, err := actions_model.GetEnvironmentByName(ctx, e.OwnerID, e.RepoID, e.Name)
		if errors.Is(err, actions_model.ErrEnvironmentNotFound) {
			if err = actions_model.CreateEnvironment(ctx, e, reviewers); !errors.Is(err, actions_model.ErrEnvironmentExists) {
				return err == nil, err
			}
			stored, err = actions_model.GetEnvironmentByName(ctx, e.OwnerID, e.RepoID, e.Name) // created by a concurrent request
		}
		if err != nil {
			return false, err
		}
		e.ID, e.Name = stored.ID, stored.Name
	}
	if err := actions_model.UpdateEnvironment(ctx, e, reviewers); err != nil {
		return false, err
	}
	emitEnvironmentRuns(ctx, e.RepoID, e.ID)
	return false, nil
}

// CreateEnvironment creates the environment e.Name of the repository with the rules and reviewers of e as
// SaveEnvironment does, but never changes one that exists: a name that is taken ignoring case is
// actions_model.ErrEnvironmentExists.
func CreateEnvironment(ctx context.Context, doer *user_model.User, e *actions_model.ActionEnvironment, userIDs, teamIDs []int64) error {
	reviewers, err := environmentReviewers(ctx, doer, e, userIDs, teamIDs)
	if err != nil {
		return err
	}
	return actions_model.CreateEnvironment(ctx, e, reviewers)
}

// SaveEnvironmentAddition saves what the repository adds to the organization environment env it inherits (see
// actions_model.SaveEnvironmentAddition), with the users and teams as its reviewers by the rules of a repository
// environment's (users with a membership path to the repository, teams of its organization), and decides the
// repository's waiting jobs of the environment again.
func SaveEnvironmentAddition(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, env *actions_model.ActionEnvironment, a *actions_model.ActionEnvironmentAddition, userIDs, teamIDs []int64) error {
	if len(userIDs)+len(teamIDs) > actions_model.MaxEnvironmentReviewers {
		return ErrTooManyReviewers
	}
	for _, ids := range [][]int64{userIDs, teamIDs} {
		if len(slices.Compact(slices.Sorted(slices.Values(ids)))) != len(ids) {
			return ErrReviewerTwice
		}
	}
	stored := map[string]bool{}
	if old, err := actions_model.GetEnvironmentAddition(ctx, env.ID, repo.ID); err != nil {
		return err
	} else if old != nil {
		rs, err := actions_model.FindAdditionReviewers(ctx, old.ID)
		if err != nil {
			return err
		}
		for _, r := range rs {
			stored[r.Key()] = true
		}
	}
	reviewers, err := checkReviewerList(ctx, doer, repo, repo.OwnerID, stored, userIDs, teamIDs)
	if err != nil {
		return err
	}
	if err := actions_model.SaveEnvironmentAddition(ctx, env, repo.ID, a, reviewers); err != nil {
		return err
	}
	emitEnvironmentRuns(ctx, repo.ID, env.ID)
	return nil
}

// DeleteEnvironmentAddition removes what the repository adds to the organization environment env (see
// actions_model.DeleteEnvironmentAddition) and decides the repository's waiting jobs of the environment again.
func DeleteEnvironmentAddition(ctx context.Context, repo *repo_model.Repository, env *actions_model.ActionEnvironment) error {
	if err := actions_model.DeleteEnvironmentAddition(ctx, env, repo.ID); err != nil {
		return err
	}
	emitEnvironmentRuns(ctx, repo.ID, env.ID)
	return nil
}

// environmentReviewers checks the list and turns the IDs into the reviewers of e (the model writers check that the
// change is the doer's own act): a user is an individual account the doer can see with a membership path to the
// repository (memberPath), or a member of the organization for its environment, a team belongs to the organization
// (that owns the repository). Only
// entries the environment doesn't list yet are checked: keeping a listed one reveals nothing new, and one whose user
// or team was deleted or hidden meanwhile must not block every other change (it stays listed until removed, and can't
// approve, so the gate stays closed).
func environmentReviewers(ctx context.Context, doer *user_model.User, e *actions_model.ActionEnvironment, userIDs, teamIDs []int64) ([]actions_model.ActionEnvironmentReviewer, error) {
	// the size of the list and duplicates are checked before any lookup, so a long list costs nothing
	if len(userIDs)+len(teamIDs) > actions_model.MaxEnvironmentReviewers {
		return nil, ErrTooManyReviewers
	}
	for _, ids := range [][]int64{userIDs, teamIDs} {
		if len(slices.Compact(slices.Sorted(slices.Values(ids)))) != len(ids) {
			return nil, ErrReviewerTwice
		}
	}
	orgID := e.OwnerID
	var repo *repo_model.Repository
	if e.RepoID != 0 {
		var err error
		if repo, err = repo_model.GetRepositoryByID(ctx, e.RepoID); err != nil {
			return nil, err
		}
		orgID = repo.OwnerID
	}
	stored := map[string]bool{}
	id := e.ID
	if id == 0 { // saved by name: the environment of that name, if there is one
		if s, err := actions_model.GetEnvironmentByName(ctx, e.OwnerID, e.RepoID, e.Name); err == nil {
			id = s.ID
		} else if !errors.Is(err, actions_model.ErrEnvironmentNotFound) {
			return nil, err
		}
	}
	if id != 0 {
		rs, err := actions_model.FindEnvironmentReviewers(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, r := range rs {
			stored[r.Key()] = true
		}
	}
	return checkReviewerList(ctx, doer, repo, orgID, stored, userIDs, teamIDs)
}

// checkReviewerList turns the IDs into reviewers by the rules of environmentReviewers for the repository (nil for an
// organization environment) of the organization orgID; stored are the keys listed already.
func checkReviewerList(ctx context.Context, doer *user_model.User, repo *repo_model.Repository, orgID int64, stored map[string]bool, userIDs, teamIDs []int64) ([]actions_model.ActionEnvironmentReviewer, error) {
	reviewers := make([]actions_model.ActionEnvironmentReviewer, 0, len(userIDs)+len(teamIDs))
	var newUserIDs []int64
	for _, id := range userIDs {
		r := actions_model.ActionEnvironmentReviewer{UserID: id}
		if !stored[r.Key()] {
			if id <= 0 {
				return nil, ErrUnknownReviewer
			}
			newUserIDs = append(newUserIDs, id)
		}
		reviewers = append(reviewers, r)
	}
	if len(newUserIDs) > 0 {
		users, err := user_model.GetUsersByIDs(ctx, newUserIDs)
		if err != nil {
			return nil, err
		}
		visible, err := user_model.VisibleToViewer(ctx, users, doer)
		if err != nil {
			return nil, err
		}
		found := 0
		for _, u := range users {
			if u.IsIndividual() && !u.IsTrashed() && visible.Contains(u.ID) { // as GetUserByID, which hides a tombstone
				found++
			}
		}
		if found != len(container.SetOf(newUserIDs...)) {
			return nil, ErrUnknownReviewer
		}
		if err := checkReviewerMembers(ctx, repo, orgID, newUserIDs); err != nil {
			return nil, err
		}
	}
	return checkReviewerTeams(ctx, orgID, stored, teamIDs, reviewers)
}

// checkReviewerMembers refuses with ErrReviewerNotMember a user without a membership path to the repository, or who is
// no member of the organization for an environment of the organization (repo nil), whoever the doer: anyone else is
// refused with one answer, so a list never tells about the account of a stranger.
func checkReviewerMembers(ctx context.Context, repo *repo_model.Repository, orgID int64, userIDs []int64) error {
	members := container.Set[int64]{}
	if repo == nil {
		var ids []int64
		if err := db.GetEngine(ctx).Table("org_user").Where("org_id = ?", orgID).In("uid", userIDs).Cols("uid").Find(&ids); err != nil {
			return err
		}
		members.AddMultiple(ids...)
	} else {
		rows, err := accessreport.Compute(ctx, accessreport.Options{RepoIDs: []int64{repo.ID}, Users: userIDs, RepoPermission: true})
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.User != nil && memberPath(row) {
				members.Add(row.User.ID)
			}
		}
	}
	for _, id := range userIDs {
		if !members.Contains(id) {
			return ErrReviewerNotMember
		}
	}
	return nil
}

// checkReviewerTeams adds the teams to the reviewers: a team not listed yet must belong to the organization orgID (of
// the environment, or that owns the repository).
func checkReviewerTeams(ctx context.Context, orgID int64, stored map[string]bool, teamIDs []int64, reviewers []actions_model.ActionEnvironmentReviewer) ([]actions_model.ActionEnvironmentReviewer, error) {
	for _, id := range teamIDs {
		r := actions_model.ActionEnvironmentReviewer{TeamID: id}
		if !stored[r.Key()] {
			team, err := org_model.GetTeamByID(ctx, id)
			if org_model.IsErrTeamNotExist(err) || (err == nil && team.OrgID != orgID) {
				return nil, ErrUnknownReviewer
			} else if err != nil {
				return nil, err
			}
		}
		reviewers = append(reviewers, r)
	}
	return reviewers, nil
}

// emitEnvironmentRuns queues the gate for the runs that have a job of the environment no runner took yet, after a
// change of its rules has committed, so those jobs are decided by the rules as they are now (a removed review releases
// them, a new one holds them) and don't wait for another event. It runs outside any transaction, after the change
// committed, so a failure here is logged and doesn't fail the change: the jobs are then decided by the next tick of
// StartDueDeployments, which finds the deployments that wait under rules changed since.
// With repoID, only the runs of that repository (its own environment, or what it adds to an organization's).
func emitEnvironmentRuns(ctx context.Context, repoID, envID int64) {
	jobs, err := actions_model.FindUnpickedEnvironmentJobs(ctx, repoID, envID)
	if err != nil {
		log.Error("FindUnpickedEnvironmentJobs after a change of environment %d: %v", envID, err)
		return
	}
	runs := map[int64]bool{}
	for _, job := range jobs {
		if runs[job.RunID] {
			continue
		}
		runs[job.RunID] = true
		if err := EmitJobsIfReady(job.RunID); err != nil {
			log.Error("EmitJobsIfReady for run %d after a change of environment %d: %v", job.RunID, envID, err)
		}
	}
}

// EnvironmentLastApprover is an environment that requires reviews, of the repository Repo or of the organization Org
// for its repository Repo, where the user is one of the last who can approve. With Addition, it is the list of
// reviewers the repository Repo adds to the organization environment Env (Org is nil then).
type EnvironmentLastApprover struct {
	UserID   int64
	Repo     *repo_model.Repository
	Org      *user_model.User // nil for an environment of the repository, and for an addition
	Env      *actions_model.ActionEnvironment
	Addition bool
}

// FindEnvironmentLastApprovers returns the environments that require reviews where some of the users (about to be
// deactivated or barred from signing in) can approve now and nobody else can, by the rule of CheckEnvironmentReviewers
// (approverReason), once for each of those users and repository: an organization environment is decided for each
// repository it applies to (actions_model.FindEnvironmentRepos), as its runs are, and what a repository adds to one
// (its own list, which needs an approval of its own) for that repository. The number of queries doesn't depend on the
// number of environments or repositories: the access of every candidate to every repository comes from one
// accessreport.Compute.
func FindEnvironmentLastApprovers(ctx context.Context, userIDs []int64) ([]*EnvironmentLastApprover, error) {
	teamIDs, err := org_model.GetTeamIDsOfUsers(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	cond := builder.In("user_id", userIDs)
	if len(teamIDs) > 0 {
		cond = builder.Or(cond, builder.In("team_id", teamIDs))
	}
	// one list of reviewers that needs an approver: an environment's own, or a repository's addition
	type reviewList struct {
		env       *actions_model.ActionEnvironment
		repos     []int64
		reviewers []*actions_model.ActionEnvironmentReviewer
		addition  bool
	}
	var envs []*actions_model.ActionEnvironment
	if err := db.GetEngine(ctx).Where("reviews_required = ?", true).And(builder.In("id",
		builder.Select("environment_id").From("action_environment_reviewer").Where(cond))).OrderBy("id").Find(&envs); err != nil {
		return nil, err
	}
	var additions []*actions_model.ActionEnvironmentAddition
	if err := db.GetEngine(ctx).Where("reviews_required = ?", true).And(builder.In("id",
		builder.Select("addition_id").From("action_environment_reviewer").Where(builder.And(cond, builder.Neq{"addition_id": 0})))).OrderBy("id").Find(&additions); err != nil {
		return nil, err
	}
	if len(envs) == 0 && len(additions) == 0 {
		return nil, nil
	}
	var envIDs, orgEnvIDs, additionIDs []int64
	for _, e := range envs {
		envIDs = append(envIDs, e.ID)
		if e.RepoID == 0 {
			orgEnvIDs = append(orgEnvIDs, e.ID)
		}
	}
	for _, a := range additions {
		additionIDs = append(additionIDs, a.ID)
		orgEnvIDs = append(orgEnvIDs, a.EnvironmentID)
	}
	additionEnvs, err := db.GetByIDs(ctx, "id", slices.Compact(slices.Sorted(slices.Values(orgEnvIDs))), &actions_model.ActionEnvironment{})
	if err != nil {
		return nil, err
	}
	covered, err := actions_model.FindEnvironmentRepos(ctx, orgEnvIDs)
	if err != nil {
		return nil, err
	}
	envRepos := map[int64][]int64{} // the repositories each organization environment applies to
	for _, c := range covered {
		envRepos[c.EnvironmentID] = append(envRepos[c.EnvironmentID], c.RepoID)
	}
	reviewers, err := actions_model.FindReviewersOfEnvironments(ctx, envIDs)
	if err != nil {
		return nil, err
	}
	byAddition, err := actions_model.FindReviewersOfAdditions(ctx, additionIDs)
	if err != nil {
		return nil, err
	}
	var lists []reviewList
	for _, e := range envs {
		repos := envRepos[e.ID]
		if e.RepoID != 0 {
			repos = []int64{e.RepoID}
		}
		lists = append(lists, reviewList{env: e, repos: repos, reviewers: reviewers[e.ID]})
	}
	for _, a := range additions {
		// an addition counts while the organization environment still applies to its repository
		if env := additionEnvs[a.EnvironmentID]; env != nil && slices.Contains(envRepos[a.EnvironmentID], a.RepoID) {
			lists = append(lists, reviewList{env: env, repos: []int64{a.RepoID}, reviewers: byAddition[a.ID], addition: true})
		}
	}
	var repoIDs, listedTeams, candidates []int64
	for _, l := range lists {
		repoIDs = append(repoIDs, l.repos...)
		for _, r := range l.reviewers {
			if r.TeamID > 0 {
				listedTeams = append(listedTeams, r.TeamID)
			} else {
				candidates = append(candidates, r.UserID)
			}
		}
	}
	var teamUsers []*org_model.TeamUser
	if len(listedTeams) > 0 {
		if err := db.GetEngine(ctx).In("team_id", listedTeams).Find(&teamUsers); err != nil {
			return nil, err
		}
	}
	members := map[int64][]*org_model.TeamUser{}
	for _, tu := range teamUsers {
		members[tu.TeamID] = append(members[tu.TeamID], tu)
		candidates = append(candidates, tu.UID)
	}
	rows, err := accessreport.Compute(ctx, accessreport.Options{RepoIDs: slices.Compact(slices.Sorted(slices.Values(repoIDs))), Users: candidates, RepoPermission: true})
	if err != nil {
		return nil, err
	}
	// who lacks two-factor authentication doesn't depend on the organization, only whether one requires it
	repos := map[int64]*repo_model.Repository{}
	anyRequired := false
	for _, row := range rows {
		repos[row.Repo.ID] = row.Repo
		anyRequired = anyRequired || twoFactorRequired(row.Repo.Owner)
	}
	missing := container.Set[int64]{}
	if anyRequired {
		if missing, err = usersWithoutTwoFactor(ctx, candidates); err != nil {
			return nil, err
		}
	}
	type repoUser struct{ repo, user int64 }
	eligible := container.Set[repoUser]{}
	for _, row := range rows {
		var m container.Set[int64]
		if twoFactorRequired(row.Repo.Owner) {
			m = missing
		}
		if row.User != nil && approverReason(row, m) == "" {
			eligible.Add(repoUser{row.Repo.ID, row.User.ID})
		}
	}
	leaving := container.SetOf(userIDs...)
	var out []*EnvironmentLastApprover
	for _, l := range lists {
		for _, repoID := range l.repos {
			repo := repos[repoID]
			if repo == nil {
				continue // in the trash, or nobody has access: nobody can approve already
			}
			approvers := container.Set[int64]{}
			for _, r := range l.reviewers {
				if r.TeamID == 0 && eligible.Contains(repoUser{repoID, r.UserID}) {
					approvers.Add(r.UserID)
				}
				for _, tu := range members[r.TeamID] {
					if tu.OrgID == repo.OwnerID && eligible.Contains(repoUser{repoID, tu.UID}) {
						approvers.Add(tu.UID)
					}
				}
			}
			if len(approvers) == 0 || slices.ContainsFunc(approvers.Values(), func(id int64) bool { return !leaving.Contains(id) }) {
				continue // nobody can approve already, or someone stays
			}
			var org *user_model.User
			if l.env.RepoID == 0 && !l.addition {
				org = repo.Owner
			}
			for _, id := range slices.Sorted(maps.Keys(approvers)) {
				out = append(out, &EnvironmentLastApprover{UserID: id, Repo: repo, Org: org, Env: l.env, Addition: l.addition})
			}
		}
	}
	return out, nil
}
