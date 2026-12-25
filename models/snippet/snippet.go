// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package snippet holds snippets: one or more files with a title and a description, owned by a user or an
// organization and versioned in a bare git repository of their own.
package snippet

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// Visibility of a snippet. The zero value is private, so a row written without it is hidden.
type Visibility int

const (
	VisibilityPrivate  Visibility = iota // the owner (an organization: its members)
	VisibilityInternal                   // every signed-in user who isn't restricted
	VisibilityPublic                     // everyone, while [snippets] ALLOW_PUBLIC is on (else internal)
)

// ParseVisibility reads the form value of a visibility.
func ParseVisibility(s string) (Visibility, bool) {
	switch s {
	case "private":
		return VisibilityPrivate, true
	case "internal":
		return VisibilityInternal, true
	case "public":
		return VisibilityPublic, true
	}
	return VisibilityPrivate, false
}

func (v Visibility) String() string {
	switch v {
	case VisibilityInternal:
		return "internal"
	case VisibilityPublic:
		return "public"
	}
	return "private"
}

// Effective is the visibility that applies: a public snippet counts as internal while public snippets aren't allowed.
func (v Visibility) Effective() Visibility {
	if v == VisibilityPublic && !setting.Snippets.AllowPublic {
		return VisibilityInternal
	}
	return v
}

// Snippet is one snippet. Its git repository is found by OwnerID and ID, which never change.
type Snippet struct {
	ID          int64              `xorm:"pk autoincr"`
	OwnerID     int64              `xorm:"INDEX NOT NULL"`
	Owner       *user_model.User   `xorm:"-"`
	Title       string             `xorm:"VARCHAR(255) NOT NULL"`
	Description string             `xorm:"TEXT"`
	Visibility  Visibility         `xorm:"INDEX NOT NULL DEFAULT 0"`
	CreatedUnix timeutil.TimeStamp `xorm:"INDEX created"`
	UpdatedUnix timeutil.TimeStamp `xorm:"INDEX updated"`
}

func init() {
	db.RegisterModel(new(Snippet))
}

// ErrSnippetNotExist is returned for a snippet that doesn't exist or that the viewer may not see.
var ErrSnippetNotExist = util.NewNotExistErrorf("snippet does not exist")

// OwnerPath is the directory of the snippets of owner ownerID, below the repository root. Its name starts with "-",
// which no user name does.
func OwnerPath(ownerID int64) string {
	return filepath.Join(setting.RepoRootPath, "-snippets", strconv.FormatInt(ownerID, 10))
}

// RepoPath is the path of the snippet's bare git repository.
func (s *Snippet) RepoPath() string {
	return filepath.Join(OwnerPath(s.OwnerID), strconv.FormatInt(s.ID, 10)+".git")
}

// Link is the web path of the snippet (below the sub-URL).
func (s *Snippet) Link() string {
	return s.Owner.HomeLink() + "/-/snippets/" + strconv.FormatInt(s.ID, 10)
}

// CloneLink is the HTTPS clone URL of the snippet.
func (s *Snippet) CloneLink() string {
	return setting.AppURL + s.Owner.Name + "/-/snippets/" + strconv.FormatInt(s.ID, 10) + ".git"
}

// LoadOwner loads the owner, a user or an organization.
func (s *Snippet) LoadOwner(ctx context.Context) (err error) {
	if s.Owner == nil {
		s.Owner, err = user_model.GetUserByID(ctx, s.OwnerID)
	}
	return err
}

// GetSnippet returns the snippet id of owner ownerID.
func GetSnippet(ctx context.Context, ownerID, id int64) (*Snippet, error) {
	s := new(Snippet)
	if has, err := db.GetEngine(ctx).Where("id = ? AND owner_id = ?", id, ownerID).Get(s); err != nil {
		return nil, err
	} else if !has {
		return nil, ErrSnippetNotExist
	}
	return s, nil
}

// Insert writes a new snippet and records it.
func Insert(ctx context.Context, s *Snippet) error {
	if _, err := db.GetEngine(ctx).Insert(s); err != nil {
		return err
	}
	return record(ctx, s, audit_model.LevelActions{Account: "account.snippet.created", Org: "org.snippet.created"},
		map[string]any{"visibility": s.Visibility.String()})
}

// Update writes title, description and visibility of s; a changed visibility is recorded.
func Update(ctx context.Context, s *Snippet) error {
	stored, err := GetSnippet(ctx, s.OwnerID, s.ID)
	if err != nil {
		return err
	}
	if _, err := db.GetEngine(ctx).ID(s.ID).Cols("title", "description", "visibility", "updated_unix").Update(s); err != nil {
		return err
	}
	if stored.Visibility == s.Visibility {
		return nil
	}
	return record(ctx, s, audit_model.LevelActions{Account: "account.snippet.visibility_changed", Org: "org.snippet.visibility_changed"},
		map[string]any{"from": stored.Visibility.String(), "to": s.Visibility.String()})
}

// Touch moves the snippet's updated time to now, after a push.
func Touch(ctx context.Context, id int64) error {
	_, err := db.GetEngine(ctx).ID(id).Cols("updated_unix").Update(&Snippet{UpdatedUnix: timeutil.TimeStampNow()})
	return err
}

// Delete removes the row of s and records it; the caller removes the git repository after the commit.
func Delete(ctx context.Context, s *Snippet) error {
	if n, err := db.GetEngine(ctx).Where("id = ? AND owner_id = ?", s.ID, s.OwnerID).Delete(new(Snippet)); err != nil {
		return err
	} else if n == 0 {
		return ErrSnippetNotExist
	}
	return record(ctx, s, audit_model.LevelActions{Account: "account.snippet.deleted", Org: "org.snippet.deleted"}, nil)
}

// DeleteByOwner removes every snippet of owner, each recorded; the caller removes OwnerPath after the commit.
func DeleteByOwner(ctx context.Context, owner *user_model.User) error {
	var snippets []*Snippet
	if err := db.GetEngine(ctx).Where("owner_id = ?", owner.ID).Find(&snippets); err != nil {
		return err
	}
	for _, s := range snippets {
		s.Owner = owner
		if err := Delete(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func record(ctx context.Context, s *Snippet, actions audit_model.LevelActions, data map[string]any) error {
	if err := s.LoadOwner(ctx); err != nil {
		return err
	}
	ev := audit_model.Event{
		Action: actions.Account, Result: audit_model.ResultSuccess, OwnerID: s.OwnerID,
		TargetType: "snippet", TargetID: s.ID, TargetName: s.Title, Data: data,
	}
	if s.Owner.IsOrganization() {
		ev.Action = actions.Org
	} else {
		ev.SubjectUserID = s.OwnerID
	}
	return audit_model.Record(ctx, ev)
}

// viewer is the user a visibility decision is made for: nil for anonymous requests and for identities that are no
// member of the instance (access token identities, the Actions user, the ghost).
func viewer(doer *user_model.User) *user_model.User {
	if doer == nil || doer.ID <= 0 || doer.IsAccessTokenBot() || !doer.IsActive || doer.ProhibitLogin {
		return nil
	}
	return doer
}

// isOwnerSide reports whether doer is owner or, for an organization, a member that the organization's two-factor
// requirement doesn't block.
func isOwnerSide(ctx context.Context, owner, doer *user_model.User) (bool, error) {
	if doer.ID == owner.ID {
		return true, nil
	}
	if !owner.IsOrganization() {
		return false, nil
	}
	if blocked, err := doer.TwoFactorBlocked(ctx, owner); err != nil || blocked {
		return false, err
	}
	return organization.IsOrganizationMember(ctx, owner.ID, doer.ID)
}

// CanRead reports whether doer may see s (its owner loaded): the owner must be visible to doer, then private needs
// the owner side, internal a signed-in user who isn't restricted (or the owner side).
func CanRead(ctx context.Context, s *Snippet, doer *user_model.User) (bool, error) {
	if err := s.LoadOwner(ctx); err != nil {
		return false, err
	}
	v := viewer(doer)
	if v != nil && v.IsAdmin {
		return true, nil
	}
	if s.Owner.IsOrganization() {
		if !organization.HasOrgOrUserVisible(ctx, s.Owner, v) {
			return false, nil
		}
	} else if !user_model.IsUserVisibleToViewer(ctx, s.Owner, v) {
		return false, nil
	}
	vis := s.Visibility.Effective()
	if vis == VisibilityPublic {
		return true, nil
	}
	if v == nil {
		return false, nil
	}
	if vis == VisibilityInternal && !v.IsRestricted {
		return true, nil
	}
	return isOwnerSide(ctx, s.Owner, v)
}

// CanWrite reports whether doer may change s: a site admin, the user who owns it, or for an organization a member
// who may create repositories there.
func CanWrite(ctx context.Context, owner, doer *user_model.User) (bool, error) {
	v := viewer(doer)
	switch {
	case v == nil:
		return false, nil
	case v.IsAdmin || v.ID == owner.ID:
		return true, nil
	case !owner.IsOrganization():
		return false, nil
	}
	return organization.CanCreateOrgRepo(ctx, owner.ID, v.ID)
}

// SearchOptions selects snippets for a list.
type SearchOptions struct {
	db.ListOptions
	OwnerID int64 // 0 = every owner the doer can see (explore)
	Doer    *user_model.User
}

// visibleCond is the SQL form of CanRead for the snippets of a list.
func visibleCond(doer *user_model.User) builder.Cond {
	v := viewer(doer)
	if v != nil && v.IsAdmin {
		return builder.Expr("1 = 1")
	}
	vis := []Visibility{VisibilityPublic}
	if !setting.Snippets.AllowPublic {
		vis = nil
	}
	if v != nil && !v.IsRestricted {
		vis = append(vis, VisibilityInternal, VisibilityPublic)
	}
	// owners whose profile the viewer can see (lists leave out private users, whose followers would see them): public
	// ones; limited ones for users who aren't restricted, and for restricted users only individuals; organizations
	// that only members see come from the owner side below
	var owners builder.Cond = builder.Eq{"visibility": structs.VisibleTypePublic}
	switch {
	case v != nil && v.IsRestricted:
		owners = builder.Eq{"visibility": structs.VisibleTypePublic, "type": user_model.UserTypeIndividual}
	case v != nil:
		owners = builder.In("visibility", structs.VisibleTypePublic, structs.VisibleTypeLimited)
	}
	cond := builder.In("snippet.visibility", vis).And(builder.In("snippet.owner_id", builder.Select("id").From("`user`").Where(owners)))
	if v != nil {
		// the owner side sees everything of its own
		cond = cond.Or(builder.Eq{"snippet.owner_id": v.ID}, builder.In("snippet.owner_id",
			builder.Select("org_id").From("org_user").Where(builder.Eq{"uid": v.ID}.
				And(builder.NotIn("org_id", repo_model.TwoFactorBlockingOrgIDs(v.ID))))))
	}
	return cond
}

// Search lists the snippets of opts that opts.Doer can see, newest change first, with their owners.
func Search(ctx context.Context, opts SearchOptions) ([]*Snippet, int64, error) {
	// an owner in the trash (or a purged user's tombstone) shows nothing
	cond := visibleCond(opts.Doer).And(builder.In("snippet.owner_id", builder.Select("id").From("`user`").Where(builder.Eq{"trashed_unix": 0})))
	if opts.OwnerID != 0 {
		cond = builder.Eq{"snippet.owner_id": opts.OwnerID}.And(cond)
	}
	sess := db.GetEngine(ctx).Where(cond).OrderBy("snippet.updated_unix DESC, snippet.id DESC")
	if opts.Page > 0 {
		sess = db.SetSessionPagination(sess, &opts)
	}
	var snippets []*Snippet
	count, err := sess.FindAndCount(&snippets)
	if err != nil {
		return nil, 0, err
	}
	ids := make([]int64, 0, len(snippets))
	for _, s := range snippets {
		ids = append(ids, s.OwnerID)
	}
	users, err := user_model.GetUsersByIDs(ctx, ids)
	if err != nil {
		return nil, 0, fmt.Errorf("GetUsersByIDs: %w", err)
	}
	owners := make(map[int64]*user_model.User, len(users))
	for _, u := range users {
		owners[u.ID] = u
	}
	for _, s := range snippets {
		if s.Owner = owners[s.OwnerID]; s.Owner == nil {
			s.Owner = user_model.NewGhostUser()
		}
	}
	return snippets, count, nil
}
