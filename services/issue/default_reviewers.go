// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package issue

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	org_model "forgejo.org/models/organization"
	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
)

// DefaultReviewerRequests asks the users and teams of the approval rules that request reviews for a review of the pull
// request, and returns what to notify once the caller's transaction is committed. It looks at the rules of every
// protected branch rule matching the base branch, whose source branch pattern matches the head branch and that apply to
// the changed files. With oldHead (the head commit before a push) only a rule with path patterns that did not apply to
// the files at oldHead is used. The requests are advisory: nobody who is the author, can't sign in, is blocked by the
// organization's two-factor requirement, can't read pull requests or already has a review or request is asked, and a
// failure for one reviewer is logged and doesn't stop the others. A user or team whose request on this pull request
// someone removed is never asked again.
func DefaultReviewerRequests(ctx context.Context, issue *issues_model.Issue, pr *issues_model.PullRequest, oldHead string) ([]*ReviewRequestNotifier, error) {
	if issue.IsClosed || pr.HasMerged || pr.IsWorkInProgress(ctx) {
		return nil, nil
	}
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return nil, err
	}
	matched, err := git_model.GetPullRequestRules(ctx, pr.BaseRepoID, pr.BaseBranch)
	if err != nil {
		return nil, err
	}
	var rules []*git_model.ApprovalRule
	for _, pb := range matched {
		approvalRules, err := pb.ApprovalRules(ctx)
		if err != nil {
			return nil, err
		}
		fileRules, err := pb.RulesFileReviewRules(ctx)
		if err != nil {
			return nil, err
		}
		approvalRules = append(approvalRules, fileRules...)
		for _, r := range approvalRules {
			// the source branch is chosen by the author: it only limits requests, never what a rule requires
			if r.RequestReviews && r.MatchesSourceBranch(pr.HeadBranch) {
				rules = append(rules, r)
			}
		}
	}
	if len(rules) == 0 {
		return nil, nil
	}

	var files, oldFiles []string
	if files, oldFiles, err = changedFiles(ctx, pr, oldHead); err != nil {
		return nil, err
	}
	// the value says whether a rule with a count asks: only then the request is official and can block
	userIDs, teamIDs := map[int64]bool{}, map[int64]bool{}
	// the timeline names the first rule with a count that asks someone, else the first rule that asks them
	userRule, teamRule := map[int64]string{}, map[int64]string{}
	budget := git_model.NewPathMatchBudget() // one for all rules, see git_model.PathMatchBudget
	// a person removed these requests: they are never made again on this pull request
	var removed []*issues_model.Comment
	if err := db.GetEngine(ctx).Cols("assignee_id", "assignee_team_id").Where("issue_id = ? AND type = ? AND removed_assignee = ?",
		issue.ID, issues_model.CommentTypeReviewRequest, true).Find(&removed); err != nil {
		return nil, err
	}
	for _, r := range rules {
		if !newlyApplies(r, budget, files, oldFiles, oldHead != "") {
			continue
		}
		ruleUserIDs, ruleTeamIDs := r.UserIDs, r.TeamIDs
		if r.PickRandom > 0 {
			if ruleUserIDs, err = pickReviewers(ctx, issue, pr, r, removed); err != nil {
				return nil, err
			}
			ruleTeamIDs = nil
		}
		for _, id := range ruleUserIDs {
			if _, ok := userRule[id]; !ok || r.RequiredCount > 0 && !userIDs[id] {
				userRule[id] = r.Name
			}
			userIDs[id] = userIDs[id] || r.RequiredCount > 0
		}
		for _, id := range ruleTeamIDs {
			if _, ok := teamRule[id]; !ok || r.RequiredCount > 0 && !teamIDs[id] {
				teamRule[id] = r.Name
			}
			teamIDs[id] = teamIDs[id] || r.RequiredCount > 0
		}
	}
	for _, c := range removed {
		delete(userIDs, c.AssigneeID)
		delete(teamIDs, c.AssigneeTeamID)
	}
	if len(userIDs)+len(teamIDs) == 0 {
		return nil, nil
	}

	if err := issue.LoadPoster(ctx); err != nil {
		return nil, err
	}
	if err := issue.LoadRepo(ctx); err != nil {
		return nil, err
	}
	if err := pr.BaseRepo.LoadOwner(ctx); err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(userIDs))
	for id := range userIDs {
		ids = append(ids, id)
	}
	users, err := user_model.GetUserByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}

	var notifiers []*ReviewRequestNotifier
	for _, u := range users {
		// a rule with a count makes an advisory request of an earlier rule a normal one
		if userIDs[u.ID] {
			if err := issues_model.MakeAdvisoryRequestOfficial(ctx, issue, u, nil); err != nil {
				log.Error("%-v MakeAdvisoryRequestOfficial of %d: %v", pr, u.ID, err)
			}
		}
		// a check that fails is no permission
		if ok, err := mayRequestReview(ctx, issue, pr, u); err != nil {
			log.Error("%-v default reviewer %d: %v", pr, u.ID, err)
			continue
		} else if !ok {
			continue
		}
		comment, err := requestUnofficially(ctx, userIDs[u.ID], userRule[u.ID], func(ctx context.Context) (*issues_model.Comment, error) {
			return issues_model.AddReviewRequest(ctx, issue, u, issue.Poster)
		})
		if err != nil {
			log.Error("%-v AddReviewRequest of %d: %v", pr, u.ID, err)
		} else if comment != nil {
			notifiers = append(notifiers, &ReviewRequestNotifier{Comment: comment, IsAdd: true, Reviewer: u})
		}
	}
	for id, official := range teamIDs {
		team, err := org_model.GetTeamByID(ctx, id)
		if err != nil {
			log.Error("%-v default reviewer team %d: %v", pr, id, err)
			continue
		}
		// teams only exist in organizations; a team must have the repository and its pull requests, or its members would learn of a pull request they can't see
		if team.OrgID != pr.BaseRepo.OwnerID || !org_model.HasTeamRepo(ctx, team.OrgID, team.ID, pr.BaseRepoID) ||
			team.UnitAccessMode(ctx, unit.TypePullRequests) < perm.AccessModeRead {
			continue
		}
		if official {
			if err := issues_model.MakeAdvisoryRequestOfficial(ctx, issue, nil, team); err != nil {
				log.Error("%-v MakeAdvisoryRequestOfficial of team %d: %v", pr, id, err)
			}
		}
		comment, err := requestUnofficially(ctx, official, teamRule[id], func(ctx context.Context) (*issues_model.Comment, error) {
			return issues_model.AddTeamReviewRequest(ctx, issue, team, issue.Poster)
		})
		if err != nil {
			log.Error("%-v AddTeamReviewRequest of %d: %v", pr, id, err)
		} else if comment != nil {
			notifiers = append(notifiers, &ReviewRequestNotifier{Comment: comment, IsAdd: true, ReviewTeam: team})
		}
	}
	return notifiers, nil
}

// pickReviewers returns r.PickRandom of the users of the rule and the members of its teams, chosen at random among
// those who may be asked. One who already reviews or was asked counts as one of them, so asking again picks nobody
// new, and one whose request a person removed is never picked.
func pickReviewers(ctx context.Context, issue *issues_model.Issue, pr *issues_model.PullRequest, r *git_model.ApprovalRule, removed []*issues_model.Comment) ([]int64, error) {
	ids := slices.Clone(r.UserIDs)
	members, err := org_model.GetTeamsMemberIDs(ctx, r.TeamIDs)
	if err != nil {
		return nil, err
	}
	for _, teamID := range r.TeamIDs {
		ids = append(ids, members[teamID]...)
	}
	ids = slices.DeleteFunc(ids, func(id int64) bool {
		return slices.ContainsFunc(removed, func(c *issues_model.Comment) bool { return c.AssigneeID == id })
	})
	slices.Sort(ids)
	ids = slices.Compact(ids)
	users, err := user_model.GetUserByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	rand.Shuffle(len(users), func(i, j int) { users[i], users[j] = users[j], users[i] })
	var picked []int64
	have := 0
	for _, u := range users {
		if have >= r.PickRandom {
			break
		}
		_, err := issues_model.GetReviewByIssueIDUserIDAndTypes(ctx, issue.ID, u.ID, []issues_model.ReviewType{
			issues_model.ReviewTypeApprove, issues_model.ReviewTypeReject, issues_model.ReviewTypeComment, issues_model.ReviewTypeRequest,
		})
		if err == nil {
			have++
			continue
		} else if !issues_model.IsErrReviewNotExist(err) {
			return nil, err
		}
		if ok, err := mayRequestReview(ctx, issue, pr, u); err != nil {
			log.Error("%-v default reviewer %d: %v", pr, u.ID, err)
		} else if ok {
			picked = append(picked, u.ID)
			have++
		}
	}
	return picked, nil
}

// newlyApplies returns whether the rule asks now: when the pull request opens or is retargeted (push false) if its
// paths match the files, and after a push only if they start to match. Paths that can't be matched
// (git_model.ApprovalRule.MatchesPaths) ask nobody: requests are advisory.
//
//	rule with paths:    matches files && !matches oldFiles
//	rule without paths: files changed now && no files changed at the old head (a pull request that opened empty)
func newlyApplies(r *git_model.ApprovalRule, budget *git_model.PathMatchBudget, files, oldFiles []string, push bool) bool {
	if push && r.PathPatterns == "" {
		return len(files) > 0 && len(oldFiles) == 0
	}
	matches, decided := r.MatchesPaths(budget, files)
	if !matches || !decided || !push {
		return matches && decided
	}
	oldMatches, oldDecided := r.MatchesPaths(budget, oldFiles)
	return oldDecided && !oldMatches
}

// requestUnofficially adds a review request with add, credited to the approval rule named rule, and, unless official,
// makes it advisory, in one transaction. The comment is nil if nothing was requested or the transaction failed.
func requestUnofficially(ctx context.Context, official bool, rule string, add func(context.Context) (*issues_model.Comment, error)) (comment *issues_model.Comment, err error) {
	err = db.WithTx(ctx, func(ctx context.Context) (err error) {
		if comment, err = add(ctx); err != nil || comment == nil {
			return err
		}
		if err = issues_model.SetReviewRequestOrigin(ctx, comment, issues_model.ReviewRequestOrigin{Rule: rule}); err != nil || official {
			return err
		}
		return issues_model.MarkReviewRequestAdvisory(ctx, comment.ReviewID)
	})
	if err != nil {
		return nil, err
	}
	return comment, nil
}

// mayRequestReview returns true if u can be asked for a review of the pull request.
func mayRequestReview(ctx context.Context, issue *issues_model.Issue, pr *issues_model.PullRequest, u *user_model.User) (bool, error) {
	// token identities have negative IDs
	if u.ID <= 0 || u.IsAccessTokenBot() || u.ID == issue.PosterID || !u.IsActive || u.ProhibitLogin {
		return false, nil
	}
	if blocked, err := u.TwoFactorBlocked(ctx, pr.BaseRepo.Owner); blocked || err != nil {
		return false, err
	}
	perm, err := access_model.GetUserRepoPermission(ctx, issue.Repo, u)
	if err != nil || !perm.CanRead(unit.TypePullRequests) {
		return false, err
	}
	_, err = issues_model.GetReviewByIssueIDUserIDAndTypes(ctx, issue.ID, u.ID, []issues_model.ReviewType{
		issues_model.ReviewTypeApprove, issues_model.ReviewTypeReject, issues_model.ReviewTypeComment, issues_model.ReviewTypeRequest,
	})
	if issues_model.IsErrReviewNotExist(err) {
		return true, nil
	}
	return false, err
}

// changedFiles returns the files merging the pull request changes on its base branch and, if oldHead is set, the files
// merging oldHead would change.
func changedFiles(ctx context.Context, pr *issues_model.PullRequest, oldHead string) (files, oldFiles []string, err error) {
	repo, err := gitrepo.OpenRepository(ctx, pr.BaseRepo)
	if err != nil {
		return nil, nil, err
	}
	defer repo.Close()
	base := git.BranchPrefix + pr.BaseBranch
	if files, err = repo.GetFilesChangedByMerge(base, pr.GetGitRefName()); err != nil || oldHead == "" {
		return files, nil, err
	}
	if oldFiles, err = repo.GetFilesChangedByMerge(base, oldHead); err != nil {
		return nil, nil, fmt.Errorf("files at %s: %w", oldHead, err)
	}
	return files, oldFiles, nil
}
