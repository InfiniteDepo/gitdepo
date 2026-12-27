// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package issues

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// ReviewLabel is a label reviewers vote on with a value when they submit a review (e.g. Verified -1..+1). It belongs
// to a repository (RepoID) or to an organization (OwnerID, for every repository of it); an organization label hides
// a repository label of the same name. Branch rules require votes with ReviewLabelRequirements.
type ReviewLabel struct {
	ID        int64  `xorm:"pk autoincr"`
	OwnerID   int64  `xorm:"UNIQUE(s) NOT NULL DEFAULT 0"` // the organization of an organization label, else 0
	RepoID    int64  `xorm:"UNIQUE(s) NOT NULL DEFAULT 0"` // the repository of a repository label, else 0
	LowerName string `xorm:"VARCHAR(255) UNIQUE(s) NOT NULL"`
	Name      string `xorm:"VARCHAR(255) NOT NULL"`
	MinValue  int    `xorm:"NOT NULL DEFAULT 0"`
	MaxValue  int    `xorm:"NOT NULL DEFAULT 1"`
	// Veto makes MinValue (below 0) a veto: a counted vote of it fails every requirement of the label.
	Veto bool `xorm:"NOT NULL DEFAULT false"`
	// ResetOnPush counts a vote only while the pull request's head is the commit it was given for.
	ResetOnPush bool `xorm:"NOT NULL DEFAULT false"`
	// Voters are who may vote a value; a value without an entry may be voted by those with write access to the code.
	Voters      []ReviewLabelVoters `xorm:"JSON TEXT"`
	CreatedUnix timeutil.TimeStamp  `xorm:"created"`
	UpdatedUnix timeutil.TimeStamp  `xorm:"updated"`
}

// ReviewLabelVoters are the users and teams that may vote Value on a label.
type ReviewLabelVoters struct {
	Value   int     `json:"value"`
	UserIDs []int64 `json:"user_ids"`
	TeamIDs []int64 `json:"team_ids"`
}

// ReviewLabelVote is a vote given with a review; the latest one of a voter on a label of a pull request is the
// current one, and value 0 takes the vote back.
type ReviewLabelVote struct {
	ID       int64  `xorm:"pk autoincr"`
	IssueID  int64  `xorm:"INDEX NOT NULL"`
	ReviewID int64  `xorm:"INDEX NOT NULL"`
	LabelID  int64  `xorm:"INDEX NOT NULL"`
	VoterID  int64  `xorm:"NOT NULL"`
	Value    int    `xorm:"NOT NULL"`
	CommitID string `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"` // the commit the review was given for
	// Dismissed is set while a maintainer has dismissed the review (DismissReview): the vote counts for nothing.
	Dismissed bool `xorm:"NOT NULL DEFAULT false"`
	// Stale is set when an update of the pull request made the vote stale, like an approval its rules dismiss or a vote
	// of a label that resets on push: it never counts again.
	Stale       bool               `xorm:"NOT NULL DEFAULT false"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
}

func init() {
	db.RegisterModel(new(ReviewLabel))
	db.RegisterModel(new(ReviewLabelVote))
}

// MaxReviewLabels is the number of review labels of a repository or an organization.
const MaxReviewLabels = 20

// MaxReviewLabelVoters is the number of users and teams that may be listed for a value of a review label.
const MaxReviewLabelVoters = 50

// VotersOf returns the entry of value, nil if there is none.
func (l *ReviewLabel) VotersOf(value int) *ReviewLabelVoters {
	if i := slices.IndexFunc(l.Voters, func(v ReviewLabelVoters) bool { return v.Value == value }); i >= 0 {
		return &l.Voters[i]
	}
	return nil
}

// IsVeto returns whether value is the veto of the label.
func (l *ReviewLabel) IsVeto(value int) bool {
	return l.Veto && value == l.MinValue
}

// FormatValue returns value with its sign, as reviewers see it (+1, 0, -1).
func FormatValue(value int) string {
	if value > 0 {
		return "+" + strconv.Itoa(value)
	}
	return strconv.Itoa(value)
}

// ReviewLabelChoice is a value of a label as reviewers choose it.
type ReviewLabelChoice struct {
	Value int
	Text  string // with its sign
}

// Choices returns the values of the label from the highest down.
func (l *ReviewLabel) Choices() []ReviewLabelChoice {
	choices := make([]ReviewLabelChoice, 0, l.MaxValue-l.MinValue+1)
	for v := l.MaxValue; v >= l.MinValue; v-- {
		choices = append(choices, ReviewLabelChoice{v, FormatValue(v)})
	}
	return choices
}

// GetReviewLabels returns the labels of the repository: those of its organization, then its own that no organization
// label hides, oldest first.
func GetReviewLabels(ctx context.Context, repo *repo_model.Repository) ([]*ReviewLabel, error) {
	var labels []*ReviewLabel
	if err := db.GetEngine(ctx).Where(builder.Or(builder.Eq{"owner_id": repo.OwnerID, "repo_id": 0}, builder.Eq{"owner_id": 0, "repo_id": repo.ID})).
		OrderBy("repo_id, id").Find(&labels); err != nil {
		return nil, err
	}
	orgNames := map[string]bool{}
	return slices.DeleteFunc(labels, func(l *ReviewLabel) bool {
		if l.RepoID == 0 {
			orgNames[l.LowerName] = true
			return false
		}
		return orgNames[l.LowerName]
	}), nil
}

// FindOwnReviewLabels returns the labels of the organization ownerID (repoID 0) or of the repository repoID.
func FindOwnReviewLabels(ctx context.Context, ownerID, repoID int64) ([]*ReviewLabel, error) {
	var labels []*ReviewLabel
	return labels, db.GetEngine(ctx).Where(ownScope(ownerID, repoID)).OrderBy("id").Find(&labels)
}

// GetOwnReviewLabel returns the label id of the organization ownerID (repoID 0) or of the repository repoID.
func GetOwnReviewLabel(ctx context.Context, ownerID, repoID, id int64) (*ReviewLabel, error) {
	l, has, err := db.Get[ReviewLabel](ctx, ownScope(ownerID, repoID).And(builder.Eq{"id": id}))
	if err != nil {
		return nil, err
	} else if !has {
		return nil, util.NewNotExistErrorf("review label %d does not exist", id)
	}
	return l, nil
}

func ownScope(ownerID, repoID int64) builder.Cond {
	if repoID != 0 {
		return builder.Eq{"owner_id": 0, "repo_id": repoID}
	}
	return builder.Eq{"owner_id": ownerID, "repo_id": 0}
}

// SaveReviewLabel checks l and inserts it (ID 0) or updates it, in the scope its OwnerID and RepoID name (one of them
// set), with an audit entry. orgID is the organization whose teams may vote (0 for a repository of a user).
func SaveReviewLabel(ctx context.Context, l *ReviewLabel, orgID int64) error {
	l.Name = strings.TrimSpace(l.Name)
	l.LowerName = strings.ToLower(l.Name)
	switch {
	case (l.OwnerID == 0) == (l.RepoID == 0):
		return util.NewInvalidArgumentErrorf("a review label belongs to a repository or an organization")
	case !git_model.ValidReviewLabelName(l.Name):
		return util.NewInvalidArgumentErrorf("a review label needs a name of at most 255 bytes without control or formatting characters")
	case l.MinValue > 0 || l.MaxValue < 1 || l.MinValue < -git_model.MaxReviewLabelValue || l.MaxValue > git_model.MaxReviewLabelValue:
		return util.NewInvalidArgumentErrorf("review label %q: values go from a minimum of 0 down to -%d to a maximum from 1 up to %d", l.Name, git_model.MaxReviewLabelValue, git_model.MaxReviewLabelValue)
	case l.Veto && l.MinValue >= 0:
		return util.NewInvalidArgumentErrorf("review label %q: only a minimum below 0 can be a veto", l.Name)
	}
	seen := map[int]bool{}
	for i := range l.Voters {
		v := &l.Voters[i]
		switch {
		case v.Value == 0 || v.Value < l.MinValue || v.Value > l.MaxValue || seen[v.Value]:
			return util.NewInvalidArgumentErrorf("review label %q: voters are listed once for each value other than 0 of the label", l.Name)
		case len(v.UserIDs)+len(v.TeamIDs) == 0 || len(v.UserIDs)+len(v.TeamIDs) > MaxReviewLabelVoters:
			return util.NewInvalidArgumentErrorf("review label %q: value %s lists from 1 to %d voters", l.Name, FormatValue(v.Value), MaxReviewLabelVoters)
		case len(v.TeamIDs) > 0 && orgID == 0:
			return util.NewInvalidArgumentErrorf("review label %q: only an organization has teams", l.Name)
		}
		seen[v.Value] = true
		slices.Sort(v.UserIDs)
		slices.Sort(v.TeamIDs)
		v.UserIDs, v.TeamIDs = slices.Compact(v.UserIDs), slices.Compact(v.TeamIDs)
		if n, err := db.GetEngine(ctx).Table("user").In("id", v.UserIDs).And("type = ?", user_model.UserTypeIndividual).Count(); err != nil {
			return err
		} else if int(n) != len(v.UserIDs) {
			return util.NewInvalidArgumentErrorf("review label %q: voters must be users", l.Name)
		}
		if n, err := db.GetEngine(ctx).Table("team").In("id", v.TeamIDs).And("org_id = ?", orgID).Count(); err != nil {
			return err
		} else if int(n) != len(v.TeamIDs) {
			return util.NewInvalidArgumentErrorf("review label %q: teams must be of the organization", l.Name)
		}
	}
	return db.WithTx(ctx, func(ctx context.Context) error {
		// the scope's row lock (a no-op UPDATE) makes the name check and the count of labels hold until the commit
		lock, id := "UPDATE `user` SET id = id WHERE id = ?", l.OwnerID
		if l.RepoID != 0 {
			lock, id = "UPDATE repository SET id = id WHERE id = ?", l.RepoID
		}
		if _, err := db.Exec(ctx, lock, id); err != nil {
			return err
		}
		taken, err := db.GetEngine(ctx).Where(ownScope(l.OwnerID, l.RepoID)).And("lower_name = ? AND id <> ?", l.LowerName, l.ID).Exist(new(ReviewLabel))
		if err != nil {
			return err
		} else if taken {
			return util.NewAlreadyExistErrorf("review label %q already exists", l.Name)
		}
		action, data := "created", l.auditFields()
		if l.ID == 0 {
			if n, err := db.GetEngine(ctx).Where(ownScope(l.OwnerID, l.RepoID)).Count(new(ReviewLabel)); err != nil {
				return err
			} else if n >= MaxReviewLabels {
				return util.NewInvalidArgumentErrorf("at most %d review labels are allowed", MaxReviewLabels)
			}
			if _, err := db.GetEngine(ctx).Insert(l); err != nil {
				return err
			}
		} else {
			stored, err := GetOwnReviewLabel(ctx, l.OwnerID, l.RepoID, l.ID)
			if err != nil {
				return err
			}
			if data = audit_model.Changes(stored.auditFields(), data); data == nil {
				return nil
			}
			action = "updated"
			if _, err := db.GetEngine(ctx).ID(l.ID).AllCols().Update(l); err != nil {
				return err
			}
		}
		return l.record(ctx, action, data)
	})
}

// DeleteReviewLabel deletes the label id of the organization ownerID (repoID 0) or of the repository repoID with its
// votes; requirements naming it fail from then on.
func DeleteReviewLabel(ctx context.Context, ownerID, repoID, id int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		l, err := GetOwnReviewLabel(ctx, ownerID, repoID, id)
		if err != nil {
			return err
		}
		if _, err := db.GetEngine(ctx).ID(id).Delete(new(ReviewLabel)); err != nil {
			return err
		}
		if _, err := db.GetEngine(ctx).Where("label_id = ?", id).Delete(new(ReviewLabelVote)); err != nil {
			return err
		}
		return l.record(ctx, "deleted", l.auditFields())
	})
}

func (l *ReviewLabel) auditFields() map[string]any {
	voters := make([]string, 0, len(l.Voters))
	for _, v := range l.Voters {
		voters = append(voters, fmt.Sprintf("%s:users=%v:teams=%v", FormatValue(v.Value), v.UserIDs, v.TeamIDs))
	}
	return map[string]any{
		"name": l.Name, "min_value": l.MinValue, "max_value": l.MaxValue, "veto": l.Veto, "reset_on_push": l.ResetOnPush,
		"voters": voters,
	}
}

// record records repo.review_label.<action> or org.review_label.<action>; the keys are literals for the catalog.
func (l *ReviewLabel) record(ctx context.Context, action string, data map[string]any) error {
	ev := audit_model.Event{TargetType: "review_label", TargetID: l.ID, TargetName: l.Name, Data: data}
	if l.RepoID != 0 {
		ev.Action = map[string]string{"created": "repo.review_label.created", "updated": "repo.review_label.updated", "deleted": "repo.review_label.deleted"}[action]
		repo, err := repo_model.GetRepositoryByID(ctx, l.RepoID)
		if err != nil {
			return err
		}
		return repo_model.RecordRepoTarget(ctx, repo, ev)
	}
	ev.Action = map[string]string{"created": "org.review_label.created", "updated": "org.review_label.updated", "deleted": "org.review_label.deleted"}[action]
	ev.Result, ev.OwnerID = audit_model.ResultSuccess, l.OwnerID
	return audit_model.Record(ctx, ev)
}

// ErrReviewLabelLosesVoters refuses to give a repository to a new owner while a value of one of its review labels lists
// only teams of the old owner: dropping them would let every code writer vote it. It is an
// ErrApprovalRuleLosesApprovers, so every place that refuses that one refuses this one too.
var ErrReviewLabelLosesVoters = fmt.Errorf("a review label of the repository lists only teams of the old owner as voters of a value: %w", git_model.ErrApprovalRuleLosesApprovers)

// ReviewLabelVoteError is a refused review label vote; it unwraps to a util.ErrPermissionDenied or
// util.ErrInvalidArgument.
type ReviewLabelVoteError struct{ Err error }

func (e ReviewLabelVoteError) Error() string { return e.Err.Error() }
func (e ReviewLabelVoteError) Unwrap() error { return e.Err }

// VoterRights decide which values a user may vote on the labels of a repository.
type VoterRights struct {
	Code    perm.AccessMode // the user's access to the code of the repository
	TeamIDs []int64         // the user's teams of the repository's owner that a label lists
}

// Allows returns whether a user with rights may vote value on the label: 0 always, a value with voters if the user is
// listed (or in a listed team) and can read the code, any other one with write access to the code.
func (l *ReviewLabel) Allows(userID int64, rights VoterRights, value int) bool {
	if value == 0 {
		return true
	}
	voters := l.VotersOf(value)
	if voters == nil {
		return rights.Code >= perm.AccessModeWrite
	}
	listed := slices.Contains(voters.UserIDs, userID) ||
		slices.ContainsFunc(voters.TeamIDs, func(id int64) bool { return slices.Contains(rights.TeamIDs, id) })
	return listed && rights.Code >= perm.AccessModeRead
}

// LoadVoterRights returns the rights of the users in repo for the labels: one permission check per user and one query
// for the teams. Only teams of the repository's owner count. Organization, project and repository tokens, the Actions
// user and users the owner's 2FA requirement blocks get none.
func LoadVoterRights(ctx context.Context, labels []*ReviewLabel, repo *repo_model.Repository, users []*user_model.User) (map[int64]VoterRights, error) {
	if err := repo.LoadOwner(ctx); err != nil {
		return nil, err
	}
	rights := make(map[int64]VoterRights, len(users))
	var userIDs []int64
	for _, u := range users {
		if u.ID <= 0 || u.IsAccessTokenBot() {
			continue
		}
		if blocked, err := u.TwoFactorBlocked(ctx, repo.Owner); err != nil {
			return nil, err
		} else if blocked {
			continue
		}
		p, err := access_model.GetUserRepoPermission(ctx, repo, u)
		if err != nil {
			return nil, err
		}
		rights[u.ID] = VoterRights{Code: p.UnitAccessMode(unit.TypeCode)}
		userIDs = append(userIDs, u.ID)
	}
	var teamIDs []int64
	for _, l := range labels {
		for _, v := range l.Voters {
			teamIDs = append(teamIDs, v.TeamIDs...)
		}
	}
	if len(teamIDs) == 0 || len(userIDs) == 0 {
		return rights, nil
	}
	var members []*organization.TeamUser
	if err := db.GetEngine(ctx).Table("team_user").Join("INNER", "team", "team.id = team_user.team_id").
		Where(builder.Eq{"team.org_id": repo.OwnerID}.And(builder.In("team_user.team_id", teamIDs)).And(builder.In("team_user.uid", userIDs))).
		Select("team_user.uid, team_user.team_id").Find(&members); err != nil {
		return nil, err
	}
	for _, m := range members {
		r := rights[m.UID]
		r.TeamIDs = append(r.TeamIDs, m.TeamID)
		rights[m.UID] = r
	}
	return rights, nil
}

// MayVote returns whether user may vote value on label in repo now (ReviewLabel.Allows).
func MayVote(ctx context.Context, label *ReviewLabel, repo *repo_model.Repository, user *user_model.User, value int) (bool, error) {
	if value == 0 {
		return true, nil
	}
	rights, err := LoadVoterRights(ctx, []*ReviewLabel{label}, repo, []*user_model.User{user})
	if err != nil {
		return false, err
	}
	return label.Allows(user.ID, rights[user.ID], value), nil
}

// CheckReviewLabelVotes checks that doer may give the votes on the pull request issue (labels by ID), and returns
// them ready to be stored with the review. A refused vote is a ReviewLabelVoteError.
func CheckReviewLabelVotes(ctx context.Context, doer *user_model.User, issue *Issue, votes map[int64]int) ([]*ReviewLabelVote, error) {
	if len(votes) == 0 {
		return nil, nil
	}
	if err := issue.LoadRepo(ctx); err != nil {
		return nil, err
	}
	labels, err := GetReviewLabels(ctx, issue.Repo)
	if err != nil {
		return nil, err
	}
	rights, err := LoadVoterRights(ctx, labels, issue.Repo, []*user_model.User{doer})
	if err != nil {
		return nil, err
	}
	checked := make([]*ReviewLabelVote, 0, len(votes))
	for _, l := range labels {
		value, ok := votes[l.ID]
		if !ok {
			continue
		}
		switch {
		case value < l.MinValue || value > l.MaxValue:
			return nil, ReviewLabelVoteError{util.NewInvalidArgumentErrorf("review label %q has values from %s to %s", l.Name, FormatValue(l.MinValue), FormatValue(l.MaxValue))}
		case value != 0 && issue.IsPoster(doer.ID):
			return nil, ReviewLabelVoteError{util.NewPermissionDeniedErrorf("you can't vote on review labels of your own pull request")}
		case !l.Allows(doer.ID, rights[doer.ID], value):
			return nil, ReviewLabelVoteError{util.NewPermissionDeniedErrorf("you may not vote %s on review label %q", FormatValue(value), l.Name)}
		}
		checked = append(checked, &ReviewLabelVote{IssueID: issue.ID, LabelID: l.ID, VoterID: doer.ID, Value: value})
	}
	if len(checked) != len(votes) {
		return nil, ReviewLabelVoteError{util.NewInvalidArgumentErrorf("unknown review label")}
	}
	return checked, nil
}

// insertReviewLabelVotes stores the votes given with review.
func insertReviewLabelVotes(ctx context.Context, review *Review, votes []*ReviewLabelVote) error {
	for _, v := range votes {
		v.ReviewID, v.CommitID = review.ID, review.CommitID
		if _, err := db.GetEngine(ctx).Insert(v); err != nil {
			return err
		}
	}
	return nil
}

// GetCurrentReviewLabelVotes returns the current vote of every voter on every label of the pull request issue, without
// those taken back (value 0) or of a dismissed review, oldest first.
func GetCurrentReviewLabelVotes(ctx context.Context, issueID int64) ([]*ReviewLabelVote, error) {
	var votes []*ReviewLabelVote
	if err := db.GetEngine(ctx).Where("issue_id = ?", issueID).OrderBy("id DESC").Find(&votes); err != nil {
		return nil, err
	}
	type key struct{ label, voter int64 }
	seen := map[key]bool{}
	votes = slices.DeleteFunc(votes, func(v *ReviewLabelVote) bool {
		k := key{v.LabelID, v.VoterID}
		dup := seen[k]
		seen[k] = true
		return dup || v.Value == 0 || v.Dismissed || v.Stale
	})
	slices.Reverse(votes)
	return votes, nil
}

// SetReviewLabelVotesDismissed marks the votes of the reviews as dismissed by a maintainer, or no longer.
func SetReviewLabelVotesDismissed(ctx context.Context, reviewIDs []int64, dismissed bool) error {
	if len(reviewIDs) == 0 {
		return nil
	}
	_, err := db.GetEngine(ctx).In("review_id", reviewIDs).Cols("dismissed").Update(&ReviewLabelVote{Dismissed: dismissed})
	return err
}

// FindLiveReviewLabelVotes returns the votes on the pull request issue that are not stale and not 0, also those of
// dismissed reviews (a review can be dismissed no longer).
func FindLiveReviewLabelVotes(ctx context.Context, issueID int64) ([]*ReviewLabelVote, error) {
	var votes []*ReviewLabelVote
	return votes, db.GetEngine(ctx).Where("issue_id = ? AND stale = ? AND value <> 0", issueID, false).Find(&votes)
}

// MarkReviewLabelVotesStale marks the votes as stale for good.
func MarkReviewLabelVotesStale(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := db.GetEngine(ctx).In("id", ids).Cols("stale").Update(&ReviewLabelVote{Stale: true})
	return err
}

// HasOrgReviewLabelVotes returns whether votes on review labels of an organization that dismissing (dismissed
// false) or restoring (true) the reviews changes were given with them: current votes other than 0 that aren't stale.
func HasOrgReviewLabelVotes(ctx context.Context, reviewIDs []int64, dismissed bool) (bool, error) {
	return db.GetEngine(ctx).Table("review_label_vote").Join("INNER", "review_label", "review_label.id = review_label_vote.label_id").
		Where(builder.In("review_label_vote.review_id", reviewIDs).And(builder.Eq{"review_label.repo_id": 0}).
			And(builder.Expr("review_label_vote.stale = ? AND review_label_vote.dismissed = ? AND review_label_vote.value <> 0", false, dismissed)).
			And(builder.Expr("NOT EXISTS (SELECT 1 FROM review_label_vote newer WHERE newer.issue_id = review_label_vote.issue_id AND newer.label_id = review_label_vote.label_id AND newer.voter_id = review_label_vote.voter_id AND newer.id > review_label_vote.id)"))).Exist()
}

// HasReviewLabelVotes returns whether votes were given with the review.
func HasReviewLabelVotes(ctx context.Context, reviewID int64) (bool, error) {
	return db.GetEngine(ctx).Where("review_id = ?", reviewID).Exist(new(ReviewLabelVote))
}

// GetReviewLabelVotesOfReviews returns the votes given with the reviews, by review ID.
func GetReviewLabelVotesOfReviews(ctx context.Context, reviewIDs []int64) (map[int64][]*ReviewLabelVote, error) {
	result := map[int64][]*ReviewLabelVote{}
	if len(reviewIDs) == 0 {
		return result, nil
	}
	var votes []*ReviewLabelVote
	if err := db.GetEngine(ctx).In("review_id", reviewIDs).OrderBy("id").Find(&votes); err != nil {
		return nil, err
	}
	for _, v := range votes {
		result[v.ReviewID] = append(result[v.ReviewID], v)
	}
	return result, nil
}

// GetReviewLabelsByIDs returns the labels by ID.
func GetReviewLabelsByIDs(ctx context.Context, ids []int64) (map[int64]*ReviewLabel, error) {
	return db.GetByIDs(ctx, "id", ids, &ReviewLabel{})
}

// ReviewLabelTeamDrop is what dropping the teams of other owners from the voters of a repository's own review labels
// changes; Apply writes it.
type ReviewLabelTeamDrop struct {
	// LostVoters are the values ("label +1") left without voters: they refuse the move.
	LostVoters []string
	labels     []*ReviewLabel
}

// PlanDropForeignReviewLabelTeams filters the voter teams of repoID's own review labels to the teams of ownerID (no
// team for a user), as git_model.PlanDropForeignTeams does for its rules. Organization labels of the new owner are not
// the repository's own.
func PlanDropForeignReviewLabelTeams(ctx context.Context, repoID, ownerID int64) (*ReviewLabelTeamDrop, error) {
	labels, err := FindOwnReviewLabels(ctx, 0, repoID)
	if err != nil {
		return nil, err
	}
	var all []int64
	for _, l := range labels {
		for _, v := range l.Voters {
			all = append(all, v.TeamIDs...)
		}
	}
	d := &ReviewLabelTeamDrop{}
	if len(all) == 0 {
		return d, nil
	}
	var kept []int64
	if err := db.GetEngine(ctx).Table("team").Where(builder.Eq{"org_id": ownerID}.And(builder.In("id", all))).Cols("id").Find(&kept); err != nil {
		return nil, err
	}
	for _, l := range labels {
		changed := false
		for i := range l.Voters {
			v := &l.Voters[i]
			n := len(v.TeamIDs)
			v.TeamIDs = slices.DeleteFunc(v.TeamIDs, func(id int64) bool { return !slices.Contains(kept, id) })
			if len(v.TeamIDs) == n {
				continue
			}
			changed = true
			if len(v.UserIDs)+len(v.TeamIDs) == 0 {
				d.LostVoters = append(d.LostVoters, l.Name+" "+FormatValue(v.Value))
			}
		}
		if changed {
			d.labels = append(d.labels, l)
		}
	}
	return d, nil
}

// Err is ErrReviewLabelLosesVoters if a value would be left without voters.
func (d *ReviewLabelTeamDrop) Err() error {
	if len(d.LostVoters) > 0 {
		return ErrReviewLabelLosesVoters
	}
	return nil
}

// Apply writes the planned voters, in the transaction of ctx, and returns how many labels changed.
func (d *ReviewLabelTeamDrop) Apply(ctx context.Context) (int64, error) {
	if err := d.Err(); err != nil {
		return 0, err
	}
	for _, l := range d.labels {
		if _, err := db.GetEngine(ctx).ID(l.ID).Cols("voters").Update(l); err != nil {
			return 0, err
		}
	}
	return int64(len(d.labels)), nil
}
