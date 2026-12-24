// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	base "forgejo.org/modules/migration"
)

// A Bitbucket import records what it writes (repo_model.BitbucketImported), so a later run updates it in place. The
// uploader calls the record functions after each insert; they do nothing outside a Bitbucket import.

type bitbucketRecordKey struct{}

func withBitbucketRecord(ctx context.Context) context.Context {
	return context.WithValue(ctx, bitbucketRecordKey{}, true)
}

func bitbucketRecording(ctx context.Context) bool {
	return ctx.Value(bitbucketRecordKey{}) != nil
}

// bitbucketWrittenComment is a review comment the uploader inserted.
type bitbucketWrittenComment struct {
	source *base.ReviewComment
	row    *issues_model.Comment
}

// bitbucketDigest is a digest of the parts, each length-prefixed so no two lists share one.
func bitbucketDigest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(strconv.Itoa(len(p)) + ":" + p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// The Bitbucket states of a reviewer.
const (
	bitbucketApproved   = "APPROVED"
	bitbucketNeedsWork  = "NEEDS_WORK"
	bitbucketUnapproved = "UNAPPROVED"
)

func bitbucketReviewerState(status string) string {
	if status == bitbucketApproved || status == bitbucketNeedsWork {
		return status
	}
	return bitbucketUnapproved
}

// bitbucketPullSource is the digest of what Bitbucket has of a pull request: what an import writes of it.
func bitbucketPullSource(pr bitbucketPullRequest) string {
	return bitbucketDigest(pr.Title, strconv.FormatBool(pr.Draft), pr.Description, pr.State, pr.FromRef.LatestCommit)
}

// bitbucketPullLocal is the digest of what gitdepo has of an imported pull request; head is its head commit.
func bitbucketPullLocal(issue *issues_model.Issue, pr *issues_model.PullRequest, head string) string {
	return bitbucketDigest(issue.Title, issue.Content, strconv.FormatBool(issue.IsClosed), strconv.FormatBool(pr.HasMerged), head)
}

// bitbucketCommentDigest is the digest of a comment's text and its task state ("", base.TaskOpen or base.TaskDone).
func bitbucketCommentDigest(text, task string) string {
	return bitbucketDigest(text, task)
}

func recordBitbucketPulls(ctx context.Context, repo *repo_model.Repository, prs []*base.PullRequest, rows []*issues_model.PullRequest) error {
	if !bitbucketRecording(ctx) {
		return nil
	}
	for i, pr := range prs {
		prCtx, ok := pr.Context.(*bitbucketPRContext)
		if !ok {
			continue
		}
		head, _ := gitRefCommit(ctx, repo, rows[i].GetGitRefName())
		if err := repo_model.SaveBitbucketImported(ctx, &repo_model.BitbucketImported{
			RepoID: repo.ID, IssueID: rows[i].IssueID, Kind: repo_model.BitbucketImportedPull, BitbucketID: pr.Number, LocalID: rows[i].IssueID,
			Source: bitbucketPullSource(prCtx.pr), Local: bitbucketPullLocal(rows[i].Issue, rows[i], head),
		}); err != nil {
			return err
		}
	}
	return nil
}

func recordBitbucketComments(ctx context.Context, repo *repo_model.Repository, comments []*base.Comment, rows []*issues_model.Comment) error {
	if !bitbucketRecording(ctx) {
		return nil
	}
	for i, c := range comments {
		prefix := 0
		if strings.HasSuffix(rows[i].Content, c.Content) {
			prefix = len(rows[i].Content) - len(c.Content) // the quote of a reply
		}
		if err := saveBitbucketComment(ctx, repo.ID, rows[i], c.Index, c.Content, c.Task, prefix); err != nil {
			return err
		}
	}
	return nil
}

func saveBitbucketComment(ctx context.Context, repoID int64, row *issues_model.Comment, bitbucketID int64, text, task string, prefix int) error {
	return repo_model.SaveBitbucketImported(ctx, &repo_model.BitbucketImported{
		RepoID: repoID, IssueID: row.IssueID, Kind: repo_model.BitbucketImportedComment, BitbucketID: bitbucketID, LocalID: row.ID,
		Source: bitbucketCommentDigest(text, task), Local: bitbucketCommentDigest(row.Content, task), PrefixLen: prefix,
	})
}

func recordBitbucketReviews(ctx context.Context, repo *repo_model.Repository, reviews []*base.Review, rows []*issues_model.Review, written []bitbucketWrittenComment) error {
	if !bitbucketRecording(ctx) {
		return nil
	}
	for _, w := range written {
		if err := saveBitbucketComment(ctx, repo.ID, w.row, w.source.ID, w.source.Content, w.source.Task, 0); err != nil {
			return err
		}
	}
	for i, review := range reviews { // in order: a reviewer's last review is their state
		var state string
		switch review.State {
		case base.ReviewStateApproved:
			state = bitbucketApproved
		case base.ReviewStateChangesRequested:
			state = bitbucketNeedsWork
		case base.ReviewStateRequestReview:
			state = bitbucketUnapproved
		default:
			continue
		}
		if err := repo_model.SaveBitbucketImported(ctx, &repo_model.BitbucketImported{
			RepoID: repo.ID, IssueID: rows[i].IssueID, Kind: repo_model.BitbucketImportedReviewer, BitbucketID: review.ReviewerID, LocalID: rows[i].ID, Source: state,
		}); err != nil {
			return err
		}
	}
	return nil
}
