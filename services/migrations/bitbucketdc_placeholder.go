// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"context"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	user_model "forgejo.org/models/user"
	issue_indexer "forgejo.org/modules/indexer/issues"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// bitbucketPlaceholderReason is why --import-users creates a user disabled.
const bitbucketPlaceholderReason = "created as a disabled placeholder: activate it, or merge it into the person's account with admin bitbucket-merge-user"

// isBitbucketPlaceholder: a user --import-users created that nobody activated since.
func isBitbucketPlaceholder(ctx context.Context, u *user_model.User) (bool, error) {
	if u.IsActive || !u.ProhibitLogin || !u.IsIndividual() {
		return false, nil
	}
	return db.GetEngine(ctx).Where("user_id = ?", u.ID).Exist(new(user_model.BitbucketImportUser))
}

// MergeBitbucketPlaceholder gives into the authorship of everything a Bitbucket placeholder stands for: the pull
// requests, comments, reviews, tasks, reactions and releases of its Bitbucket users in the repositories imported from their
// server, and those of the placeholder itself. Later imports map those Bitbucket users to into. The placeholder stays,
// disabled, for an admin to delete. It returns how many rows of each kind changed.
func MergeBitbucketPlaceholder(ctx context.Context, placeholderName, intoName string) (map[string]int64, error) {
	if setting.GetMaintenance(ctx).ReadOnly() {
		return nil, util.NewPermissionDeniedErrorf("the instance is in maintenance mode")
	}
	placeholder, err := user_model.GetUserByName(ctx, placeholderName)
	if err != nil {
		return nil, err
	}
	into, err := user_model.GetUserByName(ctx, intoName)
	if err != nil {
		return nil, err
	}
	if ok, err := isBitbucketPlaceholder(ctx, placeholder); err != nil {
		return nil, err
	} else if !ok {
		return nil, util.NewInvalidArgumentErrorf("%s is no Bitbucket placeholder: a disabled user the import created", placeholder.Name)
	}
	if into.ID == placeholder.ID || !into.IsIndividual() || !into.IsActive || into.ProhibitLogin {
		return nil, util.NewInvalidArgumentErrorf("%s is not an active user account", into.Name)
	}
	// a merge only hands over authorship: never into an account whose rights a mistaken merge would widen or narrow
	if into.IsAdmin || into.IsRestricted {
		return nil, util.NewInvalidArgumentErrorf("%s is a site administrator or a restricted user: merge into an ordinary account", into.Name)
	}
	ctx = audit_model.WithActor(ctx, &audit_model.Actor{
		Type: audit_model.ActorCLI, Credential: audit_model.Credential{Type: audit_model.CredentialCLI},
		Task: "bitbucket_merge_user",
	})

	counts := map[string]int64{}
	var issueIDs []int64
	err = db.WithTx(ctx, func(ctx context.Context) error {
		var rows []*user_model.BitbucketImportUser
		if err := db.GetEngine(ctx).Where("user_id = ?", placeholder.ID).Find(&rows); err != nil {
			return err
		}
		for _, row := range rows {
			repos := builder.Select("repo_id").From("bitbucket_origin").Where(builder.Eq{"server": row.Server}.And(builder.Neq{"repo_id": 0}))
			issues := builder.Select("id").From("issue").Where(builder.In("repo_id", repos))
			authored := func(idCol string) builder.Cond {
				return builder.Eq{"original_author_id": row.BitbucketID}.Or(builder.Eq{idCol: placeholder.ID})
			}
			var ids []int64
			if err := db.GetEngine(ctx).Table("issue").Where(builder.In("repo_id", repos).And(authored("poster_id"))).Cols("id").Find(&ids); err != nil {
				return err
			}
			issueIDs = append(issueIDs, ids...)
			// tasks have no original author: the creator is the poster of their comment, the assignee the pull
			// request's poster, as the import set them; read them before the comments and issues are handed over
			n, err := db.GetEngine(ctx).Table("pull_task").Where(builder.In("comment_id",
				builder.Select("id").From("comment").Where(builder.In("issue_id", issues).And(authored("poster_id"))))).
				In("creator_id", user_model.GhostUserID, placeholder.ID). // a task someone else made from it stays theirs
				Update(map[string]any{"creator_id": into.ID})
			if err != nil {
				return err
			}
			counts["pull_task"] += n
			if len(ids) > 0 {
				n, err = db.GetEngine(ctx).Table("pull_task").In("issue_id", ids).In("assignee_id", user_model.GhostUserID, placeholder.ID).
					Update(map[string]any{"assignee_id": into.ID})
				if err != nil {
					return err
				}
				counts["pull_task"] += n
			}
			if n, err = mergeBitbucketReactions(ctx, issues, authored("user_id"), into.ID); err != nil {
				return err
			}
			counts["reaction"] += n
			for _, u := range []struct {
				table, idCol string
				scope        builder.Cond
			}{
				{"issue", "poster_id", builder.In("repo_id", repos)},
				{"comment", "poster_id", builder.In("issue_id", issues)},
				{"review", "reviewer_id", builder.In("issue_id", issues)},
				{"release", "publisher_id", builder.In("repo_id", repos)},
			} {
				n, err := db.GetEngine(ctx).Table(u.table).Where(u.scope.And(authored(u.idCol))).
					Update(map[string]any{u.idCol: into.ID, "original_author": "", "original_author_id": 0})
				if err != nil {
					return err
				}
				counts[u.table] += n
			}
			// later imports map the Bitbucket user to into, as an existing user: they never add its Bitbucket keys
			if _, err := db.GetEngine(ctx).ID(row.ID).Cols("user_id", "merged").Update(&user_model.BitbucketImportUser{UserID: into.ID, Merged: true}); err != nil {
				return err
			}
		}
		return user_model.RecordUser(ctx, "account.user.placeholder_merged", into, map[string]any{"placeholder": placeholder.Name, "counts": counts})
	})
	if err != nil {
		return nil, err
	}
	for _, id := range issueIDs {
		issue_indexer.UpdateIssueIndexer(ctx, id)
	}
	return counts, nil
}

// mergeBitbucketReactions hands the reactions matching authored on the issues to into, deleting each that would be
// the same as one into already has (one reaction per type and user on an issue or comment).
func mergeBitbucketReactions(ctx context.Context, issues *builder.Builder, authored builder.Cond, into int64) (int64, error) {
	var mine, theirs []*issues_model.Reaction
	if err := db.GetEngine(ctx).Where(builder.In("issue_id", issues).And(authored)).OrderBy("id").Find(&theirs); err != nil || len(theirs) == 0 {
		return 0, err
	}
	if err := db.GetEngine(ctx).Where(builder.In("issue_id", issues).And(builder.Eq{"user_id": into, "original_author_id": 0})).Find(&mine); err != nil {
		return 0, err
	}
	type key struct {
		kind               string
		issueID, commentID int64
	}
	seen := map[key]bool{}
	for _, r := range mine {
		seen[key{r.Type, r.IssueID, r.CommentID}] = true
	}
	var n int64
	for _, r := range theirs {
		k := key{r.Type, r.IssueID, r.CommentID}
		var err error
		if seen[k] {
			_, err = db.GetEngine(ctx).ID(r.ID).Delete(new(issues_model.Reaction))
		} else {
			seen[k] = true
			_, err = db.GetEngine(ctx).Table("reaction").Where("id = ?", r.ID).Update(map[string]any{"user_id": into, "original_author": "", "original_author_id": 0})
		}
		if err != nil {
			return 0, err
		}
		n++
	}
	return n, nil
}
