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
)

// ErrBitbucketTeamTaken says that a team has the name of a Bitbucket grant's team but not its shape, so it is never
// used for the grant (adding members to it could widen their access).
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

// BitbucketTeam returns the team of a project's (repo nil) or a repository's grants at a mode: the existing team of
// that name if it has exactly the importer's shape (ErrBitbucketTeamTaken if it has another), else a new one when
// create is set, else organization.ErrTeamNotExist.
func BitbucketTeam(ctx context.Context, doer *user_model.User, org *organization.Organization, group *repo_model.RepoGroup, repo *repo_model.Repository, mode perm.AccessMode, create bool) (*organization.Team, error) {
	name := BitbucketTeamName(group, repo, mode)
	team, err := organization.GetTeam(ctx, org.ID, name)
	if organization.IsErrTeamNotExist(err) {
		if !create {
			return nil, err
		}
		return createBitbucketTeam(ctx, doer, org, name, mode, group, repo)
	} else if err != nil {
		return nil, err
	}
	var same bool
	if repo == nil {
		same, err = bitbucketTeamShape(ctx, team, mode, group.ID, 0)
	} else {
		same, err = bitbucketTeamShape(ctx, team, mode, 0, repo.ID)
	}
	if err != nil {
		return nil, err
	} else if !same {
		return nil, ErrBitbucketTeamTaken
	}
	return team, nil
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
