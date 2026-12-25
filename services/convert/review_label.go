// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package convert

import (
	"context"
	"slices"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	user_model "forgejo.org/models/user"
	api "forgejo.org/modules/structs"
)

func toReviewLabelRequirements(reqs []git_model.ReviewLabelRequirement) []*api.ReviewLabelRequirement {
	result := make([]*api.ReviewLabelRequirement, 0, len(reqs))
	for _, r := range reqs {
		result = append(result, &api.ReviewLabelRequirement{Label: r.Label, MinValue: r.MinValue, PathPatterns: r.PathPatterns})
	}
	return result
}

// ToReviewLabels converts review labels, with the names of their voters
func ToReviewLabels(ctx context.Context, labels []*issues_model.ReviewLabel) ([]*api.ReviewLabel, error) {
	var userIDs, teamIDs []int64
	for _, l := range labels {
		for _, v := range l.Voters {
			userIDs, teamIDs = append(userIDs, v.UserIDs...), append(teamIDs, v.TeamIDs...)
		}
	}
	users, err := user_model.GetUserByIDs(ctx, userIDs)
	if err != nil {
		return nil, err
	}
	teams, err := db.GetByIDs(ctx, "id", teamIDs, &organization.Team{})
	if err != nil {
		return nil, err
	}
	result := make([]*api.ReviewLabel, 0, len(labels))
	for _, l := range labels {
		a := &api.ReviewLabel{
			ID: l.ID, Name: l.Name, MinValue: l.MinValue, MaxValue: l.MaxValue, Veto: l.Veto, ResetOnPush: l.ResetOnPush,
			Voters: []*api.ReviewLabelVoters{}, Organization: l.RepoID == 0,
		}
		for _, v := range l.Voters {
			names := []string{}
			for _, u := range users {
				if slices.Contains(v.UserIDs, u.ID) {
					names = append(names, u.Name)
				}
			}
			teamNames := []string{}
			for _, id := range v.TeamIDs {
				if t := teams[id]; t != nil {
					teamNames = append(teamNames, t.Name)
				}
			}
			a.Voters = append(a.Voters, &api.ReviewLabelVoters{Value: v.Value, Usernames: names, Teams: teamNames})
		}
		result = append(result, a)
	}
	return result, nil
}

// toReviewLabelVotes returns the votes given with the review
func toReviewLabelVotes(ctx context.Context, reviewID int64) ([]*api.ReviewLabelVote, error) {
	votes, err := issues_model.GetReviewLabelVotesOfReview(ctx, reviewID)
	if err != nil || len(votes) == 0 {
		return []*api.ReviewLabelVote{}, err
	}
	ids := make([]int64, 0, len(votes))
	for _, v := range votes {
		ids = append(ids, v.LabelID)
	}
	labels, err := issues_model.GetReviewLabelsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	result := make([]*api.ReviewLabelVote, 0, len(votes))
	for _, v := range votes {
		if l := labels[v.LabelID]; l != nil {
			result = append(result, &api.ReviewLabelVote{Label: l.Name, Value: v.Value})
		}
	}
	return result, nil
}
