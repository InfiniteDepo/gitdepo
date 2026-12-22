// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"net/http"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/services/context"

	"xorm.io/builder"
)

// Activity is Bitbucket's RestPullRequestActivity.
type Activity struct {
	ID            int64          `json:"id"`
	CreatedDate   int64          `json:"createdDate"`
	User          *User          `json:"user"`
	Action        string         `json:"action"`
	CommentAction string         `json:"commentAction,omitempty"`
	Comment       *Comment       `json:"comment,omitempty"`
	CommentAnchor *CommentAnchor `json:"commentAnchor,omitempty"`
}

// activityTypes are the timeline entries of a pull request that are activities, with their action.
var activityTypes = map[issues_model.CommentType]string{
	issues_model.CommentTypeComment:            "COMMENTED",
	issues_model.CommentTypeCode:               "COMMENTED",
	issues_model.CommentTypeReview:             "REVIEWED", // by review type below
	issues_model.CommentTypeDismissReview:      "UNAPPROVED",
	issues_model.CommentTypeClose:              "DECLINED",
	issues_model.CommentTypeReopen:             "REOPENED",
	issues_model.CommentTypeMergePull:          "MERGED",
	issues_model.CommentTypePullRequestPush:    "RESCOPED",
	issues_model.CommentTypeChangeTitle:        "UPDATED",
	issues_model.CommentTypeChangeTargetBranch: "UPDATED",
	issues_model.CommentTypeReviewRequest:      "UPDATED",
}

// activityCond is the activities of issueID: entries of activityTypes others can see, without the review entry of a
// review that only holds code comments (the code comments are the activities).
func activityCond(issueID int64) builder.Cond {
	types := make([]issues_model.CommentType, 0, len(activityTypes))
	for t := range activityTypes {
		types = append(types, t)
	}
	return builder.Eq{"comment.issue_id": issueID}.And(builder.In("comment.type", types), visibleCommentCond(),
		builder.Not{builder.Eq{"comment.type": issues_model.CommentTypeReview, "comment.content": ""}.And(
			builder.In("comment.review_id", builder.Select("id").From("review").Where(builder.Eq{"type": issues_model.ReviewTypeComment})),
		)})
}

// ListActivities lists what happened on the pull request, newest first, ending with its opening.
func ListActivities(ctx *context.APIContext) {
	pr := Pull(ctx)
	start, limit := pageParams(ctx)
	var comments issues_model.CommentList
	if err := db.GetEngine(ctx).Where(activityCond(pr.IssueID)).Desc("comment.created_unix", "comment.id").
		Limit(limit+1, start).Find(&comments); err != nil {
		serverError(ctx, "FindComments", err)
		return
	}
	if err := comments.LoadPosters(ctx); err != nil {
		serverError(ctx, "LoadPosters", err)
		return
	}
	if err := comments.LoadReviews(ctx); err != nil {
		serverError(ctx, "LoadReviews", err)
		return
	}
	out := make([]*Activity, 0, len(comments)+1)
	for _, c := range comments {
		c.Issue = pr.Issue
		a := &Activity{ID: c.ID, CreatedDate: c.CreatedUnix.AsTime().UnixMilli(), User: toUser(ctx, c.Poster), Action: activityTypes[c.Type]}
		switch c.Type {
		case issues_model.CommentTypeComment, issues_model.CommentTypeCode:
			a.CommentAction, a.Comment, a.CommentAnchor = "ADDED", toComment(ctx, c), commentAnchor(c)
		case issues_model.CommentTypeReview:
			if c.Review != nil && c.Review.Type == issues_model.ReviewTypeApprove {
				a.Action = "APPROVED"
			} else if c.Review != nil && c.Review.Type == issues_model.ReviewTypeComment {
				a.Action, a.CommentAction, a.Comment = "COMMENTED", "ADDED", toComment(ctx, c)
			}
		}
		out = append(out, a)
	}
	opened := len(comments) <= limit // the opening is the oldest activity, right after the last entry
	if opened && len(comments) == 0 && start > 0 {
		count, err := db.GetEngine(ctx).Where(activityCond(pr.IssueID)).Count(new(issues_model.Comment))
		if err != nil {
			serverError(ctx, "CountComments", err)
			return
		}
		opened = count == int64(start)
	}
	if opened {
		if err := pr.Issue.LoadPoster(ctx); err != nil {
			serverError(ctx, "LoadPoster", err)
			return
		}
		out = append(out, &Activity{CreatedDate: pr.Issue.CreatedUnix.AsTime().UnixMilli(), User: toUser(ctx, pr.Issue.Poster), Action: "OPENED"})
	}
	ctx.JSON(http.StatusOK, newPage(out, start, limit))
}
