// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/services/context"
	issue_service "forgejo.org/services/issue"
	pull_service "forgejo.org/services/pull"
	files_service "forgejo.org/services/repository/files"

	"xorm.io/builder"
)

const (
	exNoSuchComment     = "com.atlassian.bitbucket.comment.NoSuchCommentException"
	exCommentOutOfDate  = "com.atlassian.bitbucket.comment.CommentOutOfDateException"
	exCommentPermission = "com.atlassian.bitbucket.AuthorisationException"
)

// CommentAnchor is Bitbucket's RestCommentThreadAnchor for a line of the pull request's diff.
type CommentAnchor struct {
	Path     string `json:"path"`
	Line     int64  `json:"line"`
	LineType string `json:"lineType"` // ADDED (the new side) or REMOVED (the old side)
	FileType string `json:"fileType"` // TO or FROM
	DiffType string `json:"diffType"`
}

// CommentOperations is Bitbucket's RestPermittedOperations of a comment.
type CommentOperations struct {
	Editable  bool `json:"editable"`
	Deletable bool `json:"deletable"`
}

// Comment is Bitbucket's RestComment.
type Comment struct {
	ID                  int64              `json:"id"`
	Version             int                `json:"version"`
	Text                string             `json:"text"`
	Author              *User              `json:"author"`
	CreatedDate         int64              `json:"createdDate"`
	UpdatedDate         int64              `json:"updatedDate"`
	Comments            []*Comment         `json:"comments"`
	Anchor              *CommentAnchor     `json:"anchor,omitempty"`
	Severity            string             `json:"severity"`
	State               string             `json:"state"`
	PermittedOperations *CommentOperations `json:"permittedOperations"`
}

// commentAnchor is the anchor of a code comment, nil for any other.
func commentAnchor(c *issues_model.Comment) *CommentAnchor {
	if c.Type != issues_model.CommentTypeCode {
		return nil
	}
	a := &CommentAnchor{Path: c.TreePath, Line: int64(c.UnsignedLine()), LineType: "ADDED", FileType: "TO", DiffType: "EFFECTIVE"}
	if c.Line < 0 {
		a.LineType, a.FileType = "REMOVED", "FROM"
	}
	return a
}

// mayChangeComment is the native rule for editing and deleting a comment: its poster, or a writer of pull requests.
func mayChangeComment(ctx *context.APIContext, c *issues_model.Comment) bool {
	return ctx.IsSigned() && (ctx.Doer().ID == c.PosterID || ctx.Repo().CanWriteIssuesOrPulls(true))
}

func toComment(ctx *context.APIContext, c *issues_model.Comment) *Comment {
	state := "OPEN"
	if c.IsResolved() {
		state = "RESOLVED"
	}
	may := mayChangeComment(ctx, c)
	return &Comment{
		ID: c.ID, Version: c.ContentVersion, Text: c.Content, Author: toUser(ctx, c.Poster),
		CreatedDate: c.CreatedUnix.AsTime().UnixMilli(), UpdatedDate: c.UpdatedUnix.AsTime().UnixMilli(),
		Comments: []*Comment{}, Anchor: commentAnchor(c), Severity: "NORMAL", State: state,
		PermittedOperations: &CommentOperations{Editable: may, Deletable: may},
	}
}

// visibleCommentCond keeps the comments of the pull request's timeline others can see: a code comment of a pending
// (unsubmitted) review is its reviewer's draft.
func visibleCommentCond() builder.Cond {
	return builder.Or(builder.Eq{"comment.review_id": 0}, builder.NotIn("comment.review_id",
		builder.Select("id").From("review").Where(builder.Eq{"type": issues_model.ReviewTypePending})))
}

// loadComment is the comment id of the pull request of the request, a plain or code comment others can see.
func loadComment(ctx *context.APIContext, id string) (*issues_model.Comment, bool) {
	pr := Pull(ctx)
	n, err := strconv.ParseInt(id, 10, 64)
	var c issues_model.Comment
	has := false
	if err == nil {
		has, err = db.GetEngine(ctx).Where(builder.Eq{"comment.id": n, "comment.issue_id": pr.IssueID}.
			And(builder.In("comment.type", issues_model.CommentTypeComment, issues_model.CommentTypeCode)).
			And(visibleCommentCond())).Get(&c)
	}
	if err != nil && !errors.Is(err, strconv.ErrSyntax) && !errors.Is(err, strconv.ErrRange) {
		serverError(ctx, "GetComment", err)
		return nil, false
	}
	if !has {
		writeNotFound(ctx, exNoSuchComment, fmt.Sprintf("No comment with ID %s exists on this pull request.", id))
		return nil, false
	}
	c.Issue = pr.Issue
	if err := c.LoadPoster(ctx); err != nil {
		serverError(ctx, "LoadPoster", err)
		return nil, false
	}
	return &c, true
}

func answerComment(ctx *context.APIContext, status int, id int64) {
	c, err := issues_model.GetCommentByID(ctx, id)
	if err == nil {
		err = c.LoadPoster(ctx)
	}
	if err != nil {
		serverError(ctx, "GetCommentByID", err)
		return
	}
	ctx.JSON(status, toComment(ctx, c))
}

// commentRequest is Bitbucket's comment body.
type commentRequest struct {
	Text    *string             `json:"text"`
	Version *int                `json:"version"`
	Parent  *struct{ ID int64 } `json:"parent"`
	Anchor  *CommentAnchor      `json:"anchor"`
}

// commentError answers an error of the native comment services.
func commentError(ctx *context.APIContext, title string, err error) {
	switch {
	case errors.Is(err, user_model.ErrBlockedByUser):
		writeError(ctx, http.StatusForbidden, exCommentPermission, "You are not permitted to comment on this pull request.")
	case errors.Is(err, pull_service.ErrReviewCommit):
		writeError(ctx, http.StatusConflict, exIllegalPullState, "The commits of this pull request are not available to comment on.")
	default:
		serverError(ctx, title, err)
	}
}

// CreateComment comments on the pull request: a general comment, a comment on a line of its diff (`anchor` with
// `path` and `line`, `fileType` FROM or `lineType` REMOVED for the old side) or a reply to a code comment (`parent`).
func CreateComment(ctx *context.APIContext) {
	var req commentRequest
	if !readJSON(ctx, &req) {
		return
	}
	if req.Text == nil || strings.TrimSpace(*req.Text) == "" {
		ctx.Error(http.StatusBadRequest, "", "text is required.")
		return
	}
	pr := Pull(ctx)
	var path string
	var line int64
	var replyReviewID int64
	switch {
	case req.Parent != nil:
		parent, ok := loadComment(ctx, strconv.FormatInt(req.Parent.ID, 10))
		if !ok {
			return
		}
		if parent.Type != issues_model.CommentTypeCode {
			ctx.Error(http.StatusBadRequest, "", "Replies are only supported to comments on a line of the diff.")
			return
		}
		path, line, replyReviewID = parent.TreePath, parent.Line, parent.ReviewID
	case req.Anchor != nil:
		if req.Anchor.Path == "" || req.Anchor.Line <= 0 {
			ctx.Error(http.StatusBadRequest, "", "Comments on a file need a line: anchor.path and anchor.line are required.")
			return
		}
		path, line = req.Anchor.Path, req.Anchor.Line
		if strings.EqualFold(req.Anchor.FileType, "FROM") || strings.EqualFold(req.Anchor.LineType, "REMOVED") {
			line = -line
		}
	}
	var c *issues_model.Comment
	var err error
	if path == "" {
		c, err = issue_service.CreateIssueComment(ctx, ctx.Doer(), ctx.Repo().Repository, pr.Issue, *req.Text, nil)
	} else {
		if err := pull_service.ValidateCodeCommentSuggestions(*req.Text); err != nil {
			ctx.Error(http.StatusBadRequest, "", err.Error())
			return
		}
		base, head, ok := pullRange(ctx)
		if !ok {
			return
		}
		if replyReviewID == 0 {
			// a new line comment submits the doer's pending review: never publish their drafts from here
			if _, err := issues_model.GetCurrentReview(ctx, ctx.Doer(), pr.Issue); err == nil {
				writeError(ctx, http.StatusConflict, exIllegalPullState, "You have a pending review of this pull request: finish or discard it in gitdepo first.")
				return
			} else if !issues_model.IsErrReviewNotExist(err) {
				serverError(ctx, "GetCurrentReview", err)
				return
			}
			if !checkAnchor(ctx, base, head, path, line) {
				return
			}
		}
		c, err = pull_service.CreateCodeComment(ctx, ctx.Doer(), ctx.Repo().GitRepo, pr.Issue, line, 0, *req.Text, path,
			false, replyReviewID, base, head, nil)
	}
	if err != nil {
		commentError(ctx, "CreateComment", err)
		return
	}
	answerComment(ctx, http.StatusCreated, c.ID)
}

// checkAnchor checks that path is a file the pull request changes and that line (negative: the old side) is a line of
// it on that side; on false it has answered 400.
func checkAnchor(ctx *context.APIContext, base, head, path string, line int64) bool {
	changed, _, err := git.NewCommand(ctx, "diff", "--name-only", "-z", "--no-renames").AddDynamicArguments(base, head).
		RunStdString(&git.RunOpts{Dir: ctx.Repo().GitRepo.Path})
	if err != nil {
		serverError(ctx, "git diff --name-only", err)
		return false
	}
	if !slices.Contains(strings.Split(changed, "\x00"), path) {
		ctx.Error(http.StatusBadRequest, "", "anchor.path is not a file this pull request changes.")
		return false
	}
	rev, n := head, line
	if line < 0 {
		rev, n = base, -line
	}
	lines, lerr := countLines(ctx, rev, path, n)
	if lerr != nil {
		serverError(ctx, "countLines", lerr)
		return false
	}
	if lines < n {
		ctx.Error(http.StatusBadRequest, "", "anchor.line is not a line of the file on that side of the diff.")
		return false
	}
	return true
}

// countLines counts the lines of path at rev, up to atMost; a file that isn't there has none.
func countLines(ctx *context.APIContext, rev, path string, atMost int64) (int64, error) {
	commit, err := ctx.Repo().GitRepo.GetCommit(rev)
	if err != nil {
		return 0, err
	}
	list, r, err := files_service.OpenTree(ctx, ctx.Repo().Repository, ctx.Repo().GitRepo, commit.ID.String(), path, false, false, false, 0, 1)
	if git.IsErrNotExist(err) {
		return 0, nil
	} else if err != nil {
		return 0, err
	}
	if r == nil {
		return 0, nil
	}
	defer r.Close()
	if list.Entry.Mode != git.EntryModeBlob && list.Entry.Mode != git.EntryModeExec {
		return 0, nil
	}
	var count int64
	var last byte
	buf := make([]byte, 32<<10)
	for count < atMost {
		k, err := r.Read(buf)
		if k > 0 {
			count += int64(bytes.Count(buf[:k], []byte{'\n'}))
			last = buf[k-1]
		}
		if err == io.EOF {
			if last != 0 && last != '\n' {
				count++ // a last line without a newline
			}
			break
		} else if err != nil {
			return 0, err
		}
	}
	return count, nil
}

// GetComment answers a comment of the pull request.
func GetComment(ctx *context.APIContext) {
	if c, ok := loadComment(ctx, ctx.Params("commentId")); ok {
		ctx.JSON(http.StatusOK, toComment(ctx, c))
	}
}

// commentOutOfDate answers Bitbucket's 409 for a stale comment version.
func commentOutOfDate(ctx *context.APIContext) {
	writeError(ctx, http.StatusConflict, exCommentOutOfDate,
		"You are attempting to modify a comment based on out-of-date information.")
}

// changeableComment loads the comment of the request for a change by the doer: its poster or a pull request writer.
func changeableComment(ctx *context.APIContext) (*issues_model.Comment, bool) {
	c, ok := loadComment(ctx, ctx.Params("commentId"))
	if !ok {
		return nil, false
	}
	if !mayChangeComment(ctx, c) {
		writeError(ctx, http.StatusForbidden, exCommentPermission, "You are not permitted to change this comment.")
		return nil, false
	}
	return c, true
}

// UpdateComment changes the text of a comment; `version` is required.
func UpdateComment(ctx *context.APIContext) {
	var req commentRequest
	if !readJSON(ctx, &req) {
		return
	}
	if req.Version == nil {
		ctx.Error(http.StatusBadRequest, "", "version is required.")
		return
	}
	if req.Text == nil || strings.TrimSpace(*req.Text) == "" {
		ctx.Error(http.StatusBadRequest, "", "text is required.")
		return
	}
	c, ok := changeableComment(ctx)
	if !ok {
		return
	}
	if c.Type == issues_model.CommentTypeCode {
		if err := pull_service.ValidateCodeCommentSuggestions(*req.Text); err != nil {
			ctx.Error(http.StatusBadRequest, "", err.Error())
			return
		}
	}
	oldContent := c.Content
	c.Content = *req.Text
	if err := issue_service.UpdateComment(ctx, c, *req.Version, ctx.Doer(), oldContent); errors.Is(err, issues_model.ErrCommentAlreadyChanged) {
		commentOutOfDate(ctx)
		return
	} else if err != nil {
		commentError(ctx, "UpdateComment", err)
		return
	}
	answerComment(ctx, http.StatusOK, c.ID)
}

// DeleteComment deletes a comment; `version`, if given, must be its current version.
func DeleteComment(ctx *context.APIContext) {
	version, ok := queryVersion(ctx)
	if !ok {
		return
	}
	c, ok := changeableComment(ctx)
	if !ok {
		return
	}
	var err error
	if version == nil {
		err = issue_service.DeleteComment(ctx, ctx.Doer(), c)
	} else if *version != int64(int(*version)) {
		err = issues_model.ErrCommentAlreadyChanged
	} else {
		err = issue_service.DeleteCommentAtVersion(ctx, ctx.Doer(), c, int(*version))
	}
	if errors.Is(err, issues_model.ErrCommentAlreadyChanged) {
		commentOutOfDate(ctx)
		return
	} else if err != nil {
		serverError(ctx, "DeleteComment", err)
		return
	}
	ctx.Status(http.StatusNoContent)
}
