// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"context"
	"slices"

	"forgejo.org/models/db"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// ErrApprovalRuleLosesApprovers refuses to give a repository to a new owner while an approval rule of its own branch
// rules names approvers and all of them are teams of the old owner: dropping them would let anyone approve.
var ErrApprovalRuleLosesApprovers = util.NewInvalidArgumentErrorf("an approval rule of the repository names only teams of the old owner: add approvers of the new owner first")

// ForeignTeamRule is a branch or tag rule of a repository whose lists lose teams: Kind is "branch" or "tag".
type ForeignTeamRule struct {
	Kind         string
	RuleName     string
	DroppedTeams []int64
}

// ForeignTeamDrop is what dropping the teams of other owners from a repository's own branch rules, their approval
// rules and its tag rules changes; Apply writes it.
type ForeignTeamDrop struct {
	Rules []ForeignTeamRule
	// LostApprovers are the approval rules ("branch rule/approval rule") left without approvers: they refuse the move.
	LostApprovers []string

	branches  []*ProtectedBranch
	approvals []*ApprovalRule
	tags      []*ProtectedTag
}

// PlanDropForeignTeams filters the team lists of repoID's own branch rules, their approval rules and its tag rules to
// the teams of ownerID (no team for a user): a team of the old owner must not keep pushing, merging or approving
// in the new owner's repository. The project and organization rules of the new owner are not the repository's own.
func PlanDropForeignTeams(ctx context.Context, repoID, ownerID int64) (*ForeignTeamDrop, error) {
	branches, err := FindRepoProtectedBranchRules(ctx, repoID)
	if err != nil {
		return nil, err
	}
	tags, err := GetProtectedTags(ctx, repoID)
	if err != nil {
		return nil, err
	}
	approvals := make(map[int64][]*ApprovalRule, len(branches))
	var all []int64
	for _, pb := range branches {
		all = append(all, pb.WhitelistTeamIDs...)
		all = append(all, pb.MergeWhitelistTeamIDs...)
		all = append(all, pb.ApprovalsWhitelistTeamIDs...)
		all = append(all, pb.DeleteAllowlistTeamIDs...)
		all = append(all, pb.ForcePushAllowlistTeamIDs...)
		if approvals[pb.ID], err = GetApprovalRules(ctx, pb.ID); err != nil {
			return nil, err
		}
		for _, ar := range approvals[pb.ID] {
			all = append(all, ar.TeamIDs...)
		}
	}
	for _, pt := range tags {
		all = append(all, pt.AllowlistTeamIDs...)
	}
	d := &ForeignTeamDrop{}
	if len(all) == 0 {
		return d, nil
	}
	var kept []int64
	if err := db.GetEngine(ctx).Table("team").Where(builder.Eq{"org_id": ownerID}.And(builder.In("id", all))).Cols("id").Find(&kept); err != nil {
		return nil, err
	}
	filter := func(dropped *[]int64, lists ...*[]int64) {
		for _, list := range lists {
			out := (*list)[:0:0]
			for _, id := range *list {
				if slices.Contains(kept, id) {
					out = append(out, id)
				} else if !slices.Contains(*dropped, id) {
					*dropped = append(*dropped, id)
				}
			}
			*list = out
		}
	}
	for _, pb := range branches {
		var dropped []int64
		filter(&dropped, &pb.WhitelistTeamIDs, &pb.MergeWhitelistTeamIDs, &pb.ApprovalsWhitelistTeamIDs,
			&pb.DeleteAllowlistTeamIDs, &pb.ForcePushAllowlistTeamIDs)
		if len(dropped) > 0 {
			d.branches = append(d.branches, pb)
		}
		for _, ar := range approvals[pb.ID] {
			had, n := ar.HasApprovers(), len(ar.TeamIDs)
			filter(&dropped, &ar.TeamIDs)
			if len(ar.TeamIDs) != n {
				d.approvals = append(d.approvals, ar)
			}
			if had && !ar.HasApprovers() {
				d.LostApprovers = append(d.LostApprovers, pb.RuleName+"/"+ar.Name)
			}
		}
		if len(dropped) > 0 {
			d.Rules = append(d.Rules, ForeignTeamRule{Kind: "branch", RuleName: pb.RuleName, DroppedTeams: dropped})
		}
	}
	for _, pt := range tags {
		var dropped []int64
		filter(&dropped, &pt.AllowlistTeamIDs)
		if len(dropped) > 0 {
			d.tags = append(d.tags, pt)
			d.Rules = append(d.Rules, ForeignTeamRule{Kind: "tag", RuleName: pt.NamePattern, DroppedTeams: dropped})
		}
	}
	return d, nil
}

// Err is ErrApprovalRuleLosesApprovers if an approval rule would be left without approvers.
func (d *ForeignTeamDrop) Err() error {
	if len(d.LostApprovers) > 0 {
		return ErrApprovalRuleLosesApprovers
	}
	return nil
}

// Apply writes the planned lists, in the transaction of ctx, and returns how many rules changed.
func (d *ForeignTeamDrop) Apply(ctx context.Context) (int64, error) {
	e := db.GetEngine(ctx)
	for _, pb := range d.branches {
		if _, err := e.ID(pb.ID).Cols("whitelist_team_i_ds", "merge_whitelist_team_i_ds", "approvals_whitelist_team_i_ds",
			"delete_allowlist_team_i_ds", "force_push_allowlist_team_i_ds").Update(pb); err != nil {
			return 0, err
		}
	}
	for _, ar := range d.approvals {
		if _, err := e.ID(ar.ID).Cols("team_i_ds").Update(ar); err != nil {
			return 0, err
		}
	}
	for _, pt := range d.tags {
		if _, err := e.ID(pt.ID).Cols("allowlist_team_i_ds").Update(pt); err != nil {
			return 0, err
		}
	}
	return int64(len(d.Rules)), nil
}
