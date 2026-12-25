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
	ID          int64              `xorm:"pk autoincr"`
	IssueID     int64              `xorm:"INDEX NOT NULL"`
	ReviewID    int64              `xorm:"INDEX NOT NULL"`
	LabelID     int64              `xorm:"INDEX NOT NULL"`
	VoterID     int64              `xorm:"NOT NULL"`
	Value       int                `xorm:"NOT NULL"`
	CommitID    string             `xorm:"VARCHAR(64) NOT NULL DEFAULT ''"` // the commit the review was given for
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
}

func init() {
	db.RegisterModel(new(ReviewLabel))
	db.RegisterModel(new(ReviewLabelVote))
}

// MaxReviewLabels is the number of review labels of a repository or an organization.
const MaxReviewLabels = 20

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
	case l.Name == "" || len(l.Name) > 255 || strings.ContainsFunc(l.Name, func(r rune) bool { return r < ' ' || r == 0x7f }):
		return util.NewInvalidArgumentErrorf("a review label needs a name of at most 255 characters")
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
		case len(v.UserIDs)+len(v.TeamIDs) == 0:
			return util.NewInvalidArgumentErrorf("review label %q: value %s lists no voters", l.Name, FormatValue(v.Value))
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

// MayVote returns whether user may vote value on label in repo now: 0 always, a value with voters if the user is
// listed (or in a listed team) and can read the code, any other one with write access to the code. Organization,
// project and repository tokens and the Actions user never vote.
func MayVote(ctx context.Context, label *ReviewLabel, repo *repo_model.Repository, user *user_model.User, value int) (bool, error) {
	if value == 0 {
		return true, nil
	}
	if user.ID <= 0 || user.IsAccessTokenBot() {
		return false, nil
	}
	voters := label.VotersOf(value)
	if voters == nil {
		return access_model.HasAccessUnit(ctx, user, repo, unit.TypeCode, perm.AccessModeWrite)
	}
	listed := slices.Contains(voters.UserIDs, user.ID)
	if !listed {
		var err error
		if listed, err = organization.IsUserInTeams(ctx, user.ID, voters.TeamIDs); err != nil {
			return false, err
		}
	}
	if !listed {
		return false, nil
	}
	return access_model.HasAccessUnit(ctx, user, repo, unit.TypeCode, perm.AccessModeRead)
}

// CheckReviewLabelVotes checks that doer may give the votes on the pull request issue (labels by ID), and returns
// them ready to be stored with the review.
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
	checked := make([]*ReviewLabelVote, 0, len(votes))
	for _, l := range labels {
		value, ok := votes[l.ID]
		if !ok {
			continue
		}
		if value < l.MinValue || value > l.MaxValue {
			return nil, util.NewInvalidArgumentErrorf("review label %q has values from %s to %s", l.Name, FormatValue(l.MinValue), FormatValue(l.MaxValue))
		}
		if value != 0 && issue.IsPoster(doer.ID) {
			return nil, util.NewPermissionDeniedErrorf("you can't vote on review labels of your own pull request")
		}
		if ok, err := MayVote(ctx, l, issue.Repo, doer, value); err != nil {
			return nil, err
		} else if !ok {
			return nil, util.NewPermissionDeniedErrorf("you may not vote %s on review label %q", FormatValue(value), l.Name)
		}
		checked = append(checked, &ReviewLabelVote{IssueID: issue.ID, LabelID: l.ID, VoterID: doer.ID, Value: value})
	}
	if len(checked) != len(votes) {
		return nil, util.NewInvalidArgumentErrorf("unknown review label")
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
// those taken back (value 0), oldest first.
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
		return dup || v.Value == 0
	})
	slices.Reverse(votes)
	return votes, nil
}

// GetReviewLabelVotesOfReview returns the votes given with the review.
func GetReviewLabelVotesOfReview(ctx context.Context, reviewID int64) ([]*ReviewLabelVote, error) {
	var votes []*ReviewLabelVote
	return votes, db.GetEngine(ctx).Where("review_id = ?", reviewID).OrderBy("id").Find(&votes)
}

// GetReviewLabelsByIDs returns the labels by ID.
func GetReviewLabelsByIDs(ctx context.Context, ids []int64) (map[int64]*ReviewLabel, error) {
	return db.GetByIDs(ctx, "id", ids, &ReviewLabel{})
}
