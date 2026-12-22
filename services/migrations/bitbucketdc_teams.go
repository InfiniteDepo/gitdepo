// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"context"
	"errors"

	"forgejo.org/models"
	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	repo_service "forgejo.org/services/repository"

	"xorm.io/builder"
)

// ErrBitbucketTeamTaken says that another team has the name of a new Bitbucket grant's team.
var ErrBitbucketTeamTaken = errors.New("a team of this name exists with another shape")

// BitbucketAccess is bitbucketAccess for the REST API: the access a Bitbucket permission is granted as.
func BitbucketAccess(permission string) perm.AccessMode {
	mode, _ := bitbucketAccess(permission)
	return mode
}

// BitbucketTeamName is the name of the team holding the grants of a project (repo nil) or of a repository at a
// mode: <project>[-<repo>]-<mode>, as the importer names it.
func BitbucketTeamName(group *repo_model.RepoGroup, repo *repo_model.Repository, mode perm.AccessMode) string {
	name := group.Name
	if repo != nil {
		name += "-" + repo.LowerName
	}
	return name + "-" + mode.String()
}

// BitbucketGrantTeams returns, by mode, the teams holding the Bitbucket grants of a project (repoID 0) or of a
// repository: the teams of the importer's shape linked only to the project, or holding only the repository directly.
// They are found by their link, not their name, so a rename or move of the project or repository keeps them.
func BitbucketGrantTeams(ctx context.Context, orgID, groupID, repoID int64) (map[perm.AccessMode][]*organization.Team, error) {
	sess := db.GetEngine(ctx).Table("team").Select("`team`.*").
		Where(builder.Eq{"`team`.org_id": orgID}).And(builder.In("`team`.authorize", perm.AccessModeRead, perm.AccessModeWrite))
	if repoID == 0 {
		sess.Join("INNER", "team_group", "team_group.team_id = `team`.id").And(builder.Eq{"team_group.group_id": groupID})
	} else {
		groupID = 0
		sess.Join("INNER", "team_repo", "team_repo.team_id = `team`.id").And(builder.Eq{"team_repo.repo_id": repoID, "team_repo.via_group": false})
	}
	var found []*organization.Team
	if err := sess.OrderBy("`team`.id").Find(&found); err != nil {
		return nil, err
	}
	teams := make(map[perm.AccessMode][]*organization.Team, 2)
	for _, team := range found {
		if same, err := bitbucketTeamShape(ctx, team, team.AccessMode, groupID, repoID); err != nil {
			return nil, err
		} else if same {
			teams[team.AccessMode] = append(teams[team.AccessMode], team)
		}
	}
	return teams, nil
}

// NewBitbucketTeam creates the team of a project's (repo nil) or a repository's grants at a mode, named as the
// importer names it; ErrBitbucketTeamTaken if another team has that name.
func NewBitbucketTeam(ctx context.Context, doer *user_model.User, org *organization.Organization, group *repo_model.RepoGroup, repo *repo_model.Repository, mode perm.AccessMode) (*organization.Team, error) {
	team, err := createBitbucketTeam(ctx, doer, org, BitbucketTeamName(group, repo, mode), mode, group, repo)
	if organization.IsErrTeamAlreadyExist(err) {
		return nil, ErrBitbucketTeamTaken
	}
	return team, err
}

// DeleteBitbucketProjectTeams deletes the teams of a project's grants (BitbucketGrantTeams), as the project goes.
func DeleteBitbucketProjectTeams(ctx context.Context, orgID, groupID int64) error {
	teams, err := BitbucketGrantTeams(ctx, orgID, groupID, 0)
	if err != nil {
		return err
	}
	for _, list := range teams {
		for _, team := range list {
			if err := models.DeleteTeam(ctx, team); err != nil {
				return err
			}
		}
	}
	return nil
}

// createBitbucketTeam creates a team with Code and pull requests at the mode, linked to the project (repo nil) or
// holding only the repository.
func createBitbucketTeam(ctx context.Context, doer *user_model.User, org *organization.Organization, name string, mode perm.AccessMode, group *repo_model.RepoGroup, repo *repo_model.Repository) (*organization.Team, error) {
	team := &organization.Team{OrgID: org.ID, Name: name, AccessMode: mode, Units: []*organization.TeamUnit{
		{OrgID: org.ID, Type: unit.TypeCode, AccessMode: mode},
		{OrgID: org.ID, Type: unit.TypePullRequests, AccessMode: mode},
	}}
	err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := models.NewTeam(ctx, team); err != nil {
			return err
		}
		if repo == nil {
			return repo_service.LinkTeamToRepoGroup(ctx, doer, org, team.ID, group.ID)
		}
		if err := models.AddRepository(ctx, team, repo); err != nil {
			return err
		}
		return organization.RecordTeamRepo(ctx, "org.team.repo_added", team, repo)
	})
	if err != nil {
		return nil, err
	}
	return team, nil
}
