// Copyright 2019 The Gitea Authors.
// All rights reserved.
// SPDX-License-Identifier: MIT

package pull

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"time"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
	"forgejo.org/modules/markup/markdown"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	notify_service "forgejo.org/services/notify"
)

// ErrDismissRequestOnClosedPR represents an error when an user tries to dismiss a review associated to a closed or merged PR.
type ErrDismissRequestOnClosedPR struct{}

// IsErrDismissRequestOnClosedPR checks if an error is an ErrDismissRequestOnClosedPR.
func IsErrDismissRequestOnClosedPR(err error) bool {
	_, ok := err.(ErrDismissRequestOnClosedPR)
	return ok
}

func (err ErrDismissRequestOnClosedPR) Error() string {
	return "can't dismiss a review associated to a closed or merged PR"
}

func (err ErrDismissRequestOnClosedPR) Unwrap() error {
	return util.ErrPermissionDenied
}

// checkInvalidation checks if the line of code comment got changed by another commit.
// If the line got changed the comment is going to be invalidated.
func checkInvalidation(ctx context.Context, c *issues_model.Comment, repo *repo_model.Repository, newCommitID string) error {
	reverseBlame, err := c.ResolveCurrentLine(ctx, repo, newCommitID)
	if err != nil {
		log.Warn("ResolveCurrentLine failed: %s", err.Error())
		return nil
	}
	if reverseBlame.CommitID != newCommitID {
		c.Invalidated = true
		return issues_model.UpdateCommentInvalidate(ctx, c)
	}

	// For multi-line comments, check additional lines in the range
	if c.ExtraLinesCount > 0 {
		invalidated, err := checkMultiLineInvalidation(ctx, c, repo, newCommitID)
		if err != nil {
			log.Warn("checkMultiLineInvalidation failed: %s", err.Error())
		} else if invalidated {
			c.Invalidated = true
			return issues_model.UpdateCommentInvalidate(ctx, c)
		}
	}

	return nil
}

// checkMultiLineInvalidation checks if any additional line in a multi-line comment range
// has been changed. Returns true if the comment should be invalidated.
// Uses cached results via Comment.CheckLineRangeValid.
func checkMultiLineInvalidation(ctx context.Context, c *issues_model.Comment, repo *repo_model.Repository, newCommitID string) (bool, error) {
	valid, err := c.CheckLineRangeValid(ctx, repo, newCommitID)
	if err != nil {
		return false, err
	}
	return !valid, nil
}

// InvalidateCodeComments will lookup the prs for code comments which got invalidated by change
func InvalidateCodeComments(ctx context.Context, prs issues_model.PullRequestList, doer *user_model.User, repo *repo_model.Repository, newCommitID string) error {
	if len(prs) == 0 {
		return nil
	}
	issueIDs := prs.GetIssueIDs()

	codeComments, err := db.Find[issues_model.Comment](ctx, issues_model.FindCommentsOptions{
		ListOptions: db.ListOptionsAll,
		Type:        issues_model.CommentTypeCode,
		Invalidated: optional.Some(false),
		IssueIDs:    issueIDs,
	})
	if err != nil {
		return fmt.Errorf("find code comments: %v", err)
	}
	for _, comment := range codeComments {
		if err := checkInvalidation(ctx, comment, repo, newCommitID); err != nil {
			return err
		}
	}
	return nil
}

// ValidateCodeCommentLineRange validates the extra_lines_count of a (multi-line) code comment: it must
// not be negative and the resulting range must not span more than setting.UI.MaxCodeCommentLines lines
// (0 = no limit). It is the single source of truth shared by the web and API creation handlers.
func ValidateCodeCommentLineRange(extraLinesCount int64) error {
	if extraLinesCount < 0 {
		return fmt.Errorf("extra_lines_count must be >= 0")
	}
	if setting.UI.MaxCodeCommentLines > 0 && extraLinesCount+1 > int64(setting.UI.MaxCodeCommentLines) {
		return fmt.Errorf("a code comment may span at most %d lines", setting.UI.MaxCodeCommentLines)
	}
	return nil
}

// ErrMultipleSuggestions is returned when a code comment carries more than one suggestion block.
var ErrMultipleSuggestions = errors.New("a review comment may contain at most one suggestion")

// ValidateCodeCommentSuggestions ensures a code comment carries at most one suggestion block
func ValidateCodeCommentSuggestions(content string) error {
	if len(markdown.ExtractSuggestions(content)) > 1 {
		return ErrMultipleSuggestions
	}
	return nil
}

// reviewMergeBase returns the merge base a review of pr made now is made against, empty if it can't be told: a review
// without one never comes back from stale by the head alone.
func reviewMergeBase(ctx context.Context, pr *issues_model.PullRequest) string {
	mergeBase, err := mergeBaseOf(ctx, pr)
	if err != nil {
		log.Warn("%-v merge base: %v", pr, err)
	}
	return mergeBase
}

// checkCanReview refuses users blocked by the owner of the repository. A block by the poster of the
// pull request doesn't count: it must not keep a reviewer from requesting changes.
func checkCanReview(ctx context.Context, doer *user_model.User, issue *issues_model.Issue) error {
	if err := issue.LoadRepo(ctx); err != nil {
		return err
	}
	if user_model.IsBlocked(ctx, issue.Repo.OwnerID, doer.ID) {
		return user_model.ErrBlockedByUser
	}
	return nil
}

// CreateCodeComment creates a comment on the code line
func CreateCodeComment(ctx context.Context, doer *user_model.User, gitRepo *git.Repository,
	issue *issues_model.Issue, line, extraLinesCount int64, content, treePath string, pendingReview bool,
	replyReviewID int64, beforeCommitID, latestCommitID string, attachments []string,
) (*issues_model.Comment, error) {
	var (
		existsReview bool
		err          error
	)

	if err := checkCanReview(ctx, doer, issue); err != nil {
		return nil, err
	}
	if latestCommitID != "" {
		if err := issue.LoadPullRequest(ctx); err != nil {
			return nil, err
		}
		if latestCommitID, err = ReviewCommit(ctx, gitRepo, issue.PullRequest, latestCommitID); err != nil {
			return nil, err
		}
	}

	// CreateCodeComment() is used for:
	// - Single comments
	// - Comments that are part of a review
	// - Comments that reply to an existing review

	if !pendingReview && replyReviewID != 0 {
		// It's not part of a review; maybe a reply to a review comment or a single comment.
		// Check if there are reviews for that line already; if there are, this is a reply
		if existsReview, err = issues_model.ReviewExists(ctx, issue, treePath, line); err != nil {
			return nil, err
		}
	}

	// Comments that are replies don't require a review header to show up in the issue view
	if !pendingReview && existsReview {
		if err = issue.LoadRepo(ctx); err != nil {
			return nil, err
		}

		comment, err := CreateCodeCommentKnownReviewID(ctx,
			doer,
			issue.Repo,
			issue,
			content,
			treePath,
			beforeCommitID,
			latestCommitID,
			line,
			extraLinesCount,
			replyReviewID,
			attachments,
		)
		if err != nil {
			return nil, err
		}

		mentions, err := issues_model.FindAndUpdateIssueMentions(ctx, issue, doer, comment.Content)
		if err != nil {
			return nil, err
		}

		notify_service.CreateIssueComment(ctx, doer, issue.Repo, issue, comment, mentions)

		return comment, nil
	}

	review, err := issues_model.GetCurrentReview(ctx, doer, issue)
	if err != nil {
		if !issues_model.IsErrReviewNotExist(err) {
			return nil, err
		}

		if err := issue.LoadPullRequest(ctx); err != nil {
			return nil, err
		}
		mergeBase := reviewMergeBase(ctx, issue.PullRequest)
		if review, err = issues_model.CreateReview(ctx, issues_model.CreateReviewOptions{
			Type:      issues_model.ReviewTypePending,
			Reviewer:  doer,
			Issue:     issue,
			Official:  false,
			CommitID:  latestCommitID,
			MergeBase: mergeBase,
		}); err != nil {
			return nil, err
		}
	}

	comment, err := CreateCodeCommentKnownReviewID(ctx,
		doer,
		issue.Repo,
		issue,
		content,
		treePath,
		beforeCommitID,
		latestCommitID,
		line,
		extraLinesCount,
		review.ID,
		attachments,
	)
	if err != nil {
		return nil, err
	}

	if !pendingReview && !existsReview {
		// Submit the review we've just created so the comment shows up in the issue view
		if _, _, err = SubmitReview(ctx, doer, gitRepo, issue, issues_model.ReviewTypeComment, "", latestCommitID, nil); err != nil {
			return nil, err
		}
	}

	// NOTICE: if it's a pending review the notifications will not be fired until user submit review.

	return comment, nil
}

// CreateCodeCommentKnownReviewID creates a plain code comment at the specified line / path
func CreateCodeCommentKnownReviewID(ctx context.Context, doer *user_model.User, repo *repo_model.Repository,
	issue *issues_model.Issue, content, treePath, beforeCommitID, afterCommitID string,
	line, extraLinesCount, reviewID int64, attachments []string,
) (*issues_model.Comment, error) {
	if err := checkCanReview(ctx, doer, issue); err != nil {
		return nil, err
	}

	var commitID, blamedCommitID, patch string
	blamedLine := line
	if err := issue.LoadPullRequest(ctx); err != nil {
		return nil, fmt.Errorf("LoadPullRequest: %w", err)
	}
	pr := issue.PullRequest
	if err := pr.LoadBaseRepo(ctx); err != nil {
		return nil, fmt.Errorf("LoadBaseRepo: %w", err)
	}
	gitRepo, closer, err := gitrepo.RepositoryFromContextOrOpen(ctx, pr.BaseRepo)
	if err != nil {
		return nil, fmt.Errorf("RepositoryFromContextOrOpen: %w", err)
	}
	defer closer.Close()

	invalidated := false
	head := pr.GetGitRefName()

	if reviewID != 0 {
		// If the comment is a reply to an existing comment, populate properties based upon the comment we're replying
		// to (commit, patch, etc.) rather than recalculating those unnecessarily.  The UI also doesn't provide enough
		// context (eg. before_commit_id, after_commit_id) to calculate this.
		first, err := issues_model.FindComments(ctx, &issues_model.FindCommentsOptions{
			ReviewID: reviewID,
			Line:     line,
			TreePath: treePath,
			Type:     issues_model.CommentTypeCode,
			ListOptions: db.ListOptions{
				PageSize: 1,
				Page:     1,
			},
		})
		if err == nil && len(first) > 0 {
			commitID = first[0].CommitSHA
			invalidated = first[0].Invalidated
			patch = first[0].Patch
		} else if err != nil && !issues_model.IsErrCommentNotExist(err) {
			return nil, fmt.Errorf("Find first comment for %d line %d path %s. Error: %w", reviewID, line, treePath, err)
		} else {
			review, err := issues_model.GetReviewByID(ctx, reviewID)
			if err == nil && len(review.CommitID) > 0 {
				head = review.CommitID
			} else if err != nil && !issues_model.IsErrReviewNotExist(err) {
				return nil, fmt.Errorf("GetReviewByID %d. Error: %w", reviewID, err)
			}
		}
	}

	if len(commitID) == 0 {
		if line > 0 {
			// FIXME validate treePath
			// Get latest commit referencing the commented line
			// No need for get commit for base branch changes
			commit, lineres, err := gitRepo.LineBlame(afterCommitID, treePath, uint64(line))
			if err == nil {
				blamedCommitID = commit.ID.String()
				blamedLine = int64(lineres)
			} else if !errors.Is(err, git.ErrBlameFileDoesNotExist) && !errors.Is(err, git.ErrBlameFileNotEnoughLines) {
				return nil, fmt.Errorf("LineBlame[%s, %s, %s, %d]: %w", pr.GetGitRefName(), gitRepo.Path, treePath, line, err)
			}
		} else {
			// Commenting on a line that was removed. In this case, what we want to track in the comment is which line of
			// code was this, in the last commit that the line of code actually existed in. We'll use a reverse git blame to
			// identify this, from the PR base -> commit being viewed.
			blame, err := gitRepo.ReverseLineBlame(beforeCommitID, treePath, uint64(-1*line), afterCommitID)
			if err != nil {
				return nil, fmt.Errorf("ReverseLineBlame[%s, %s, %d, %s]: %w", beforeCommitID, treePath, -1*line, afterCommitID, err)
			}

			// Convert to a right-hand (proposed) comment only when EVERY line of the range still exists at head
			// (whole selection unchanged); if any line was removed or modified, keep it on the previous side.
			rangeStillExists := blame.CommitID == afterCommitID
			for i := int64(1); rangeStillExists && i <= extraLinesCount; i++ {
				lineBlame, err := gitRepo.ReverseLineBlame(beforeCommitID, treePath, uint64(-1*line)+uint64(i), afterCommitID)
				if err != nil {
					return nil, fmt.Errorf("ReverseLineBlame[%s, %s, %d, %s]: %w", beforeCommitID, treePath, -1*line+i, afterCommitID, err)
				}
				if lineBlame.CommitID != afterCommitID {
					rangeStillExists = false
				}
			}

			switch {
			case rangeStillExists:
				commit, lineres, err := gitRepo.LineBlame(afterCommitID, treePath, blame.LineNumber)
				if err == nil {
					blamedCommitID = commit.ID.String()
					blamedLine = int64(lineres)
				} else if !errors.Is(err, git.ErrBlameFileDoesNotExist) && !errors.Is(err, git.ErrBlameFileNotEnoughLines) {
					return nil, fmt.Errorf("LineBlame[%s, %s, %s, %d]: %w", pr.GetGitRefName(), gitRepo.Path, treePath, line, err)
				}
			case blame.CommitID == afterCommitID:
				// First line still exists but a later one changed
				blamedCommitID = beforeCommitID
				// retain negative line numbering to identify we're commenting on the "previous" side of the diff
				blamedLine = line
			default:
				blamedCommitID = blame.CommitID
				// retain negative line numbering to identify we're commenting on the "previous" side of the diff
				blamedLine = -1 * int64(blame.LineNumber)
			}
		}
	} else {
		blamedCommitID = commitID
	}

	// Only fetch diff if comment is review comment
	if len(patch) == 0 && reviewID != 0 {
		if len(commitID) == 0 {
			commitID, err = gitRepo.GetRefCommitID(head)
			if err != nil {
				return nil, fmt.Errorf("GetRefCommitID[%s]: %w", head, err)
			}
		}
		if len(blamedCommitID) == 0 {
			blamedCommitID = commitID
		}
		reader, writer := io.Pipe()
		defer func() {
			_ = reader.Close()
			_ = writer.Close()
		}()
		go func() {
			if err := git.GetRepoRawDiffForFile(gitRepo, beforeCommitID, afterCommitID, git.RawDiffNormal, treePath, writer); err != nil {
				_ = writer.CloseWithError(fmt.Errorf("GetRawDiffForLine[%s, %s, %s, %s]: %w", gitRepo.Path, pr.MergeBase, afterCommitID, treePath, err))
				return
			}
			_ = writer.Close()
		}()

		// For multi-line comments, center the patch on the last line and expand context to include the full range
		displayLine := int64((&issues_model.Comment{Line: line, ExtraLinesCount: extraLinesCount}).UnsignedDisplayLine())
		contextLines := setting.UI.CodeCommentLines + int(extraLinesCount)
		patch, err = git.CutDiffAroundLine(reader, displayLine, line < 0, contextLines)
		if err != nil {
			// The anchored commit may be gone (e.g. force-push before a migration), so the hunk
			// can't be produced. Store the comment without context, like the importer.
			log.Warn("CreateCodeComment: storing comment without diff context: %v", err)
			patch = ""
		}
	}
	return issues_model.CreateComment(ctx, &issues_model.CreateCommentOptions{
		Type:            issues_model.CommentTypeCode,
		Doer:            doer,
		Repo:            repo,
		Issue:           issue,
		Content:         content,
		LineNum:         blamedLine,
		ExtraLinesCount: extraLinesCount,
		TreePath:        treePath,
		CommitSHA:       blamedCommitID,
		ReviewID:        reviewID,
		Patch:           patch,
		Invalidated:     invalidated,
		Attachments:     attachments,
	})
}

// ErrReviewCommit is the refusal of a review that names a commit which is not one of its pull request.
var ErrReviewCommit = util.NewInvalidArgumentErrorf("the commit is not one of the pull request")

// ReviewCommitTimeout bounds the check that a review's commit is one of its pull request.
var ReviewCommitTimeout = 30 * time.Second

// reviewCommitPattern is a commit ID, full or abbreviated.
var reviewCommitPattern = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)

// ReviewCommit returns the full ID of the commit a review of pr names: the head for an empty commitID or "HEAD", else
// a commit in the history of the head (the head itself or an earlier commit of the pull request), by its full or
// abbreviated ID. Anything else is refused with ErrReviewCommit, as is a pull request without a head. A check that
// fails or takes too long refuses the review as busy, to be tried again. gitRepo is the base repository.
func ReviewCommit(ctx context.Context, gitRepo *git.Repository, pr *issues_model.PullRequest, commitID string) (string, error) {
	head, err := gitRepo.GetRefCommitID(pr.GetGitRefName())
	if git.IsErrNotExist(err) {
		return "", ErrReviewCommit
	} else if err != nil {
		return "", err
	}
	return reviewCommit(ctx, gitRepo, pr.BaseRepoID, head, commitID)
}

func reviewCommit(ctx context.Context, gitRepo *git.Repository, repoID int64, head, commitID string) (string, error) {
	if commitID == "" || commitID == "HEAD" || commitID == head {
		return head, nil
	}
	// only a commit ID: a name (a branch, another pull request's ref) is no commit of the pull request
	if !reviewCommitPattern.MatchString(commitID) {
		return "", ErrReviewCommit
	}
	commit, err := gitRepo.GetCommit(commitID)
	if git.IsErrNotExist(err) {
		return "", ErrReviewCommit
	} else if err != nil {
		log.Error("GetCommit %s in %s: %v", commitID, gitRepo.Path, err)
		return "", repo_model.ErrSwitchingStorage{RepoID: repoID}
	}
	id := commit.ID.String()
	if id == head {
		return head, nil
	}
	_, _, runErr := git.NewCommand(ctx, "merge-base", "--is-ancestor").AddDynamicArguments(id, head).
		RunStdString(&git.RunOpts{Dir: gitRepo.Path, Timeout: ReviewCommitTimeout})
	if runErr == nil {
		return id, nil
	} else if git.IsErrorExitCode(runErr, 1) {
		return "", ErrReviewCommit
	}
	log.Error("merge-base --is-ancestor %s %s in %s: %v", id, head, gitRepo.Path, runErr)
	return "", repo_model.ErrSwitchingStorage{RepoID: repoID}
}

// SubmitReview creates a review out of the existing pending review or creates a new one if no pending review exist
// labelVotes are the review label votes given with the review, by label ID (see issues_model.CheckReviewLabelVotes).
func SubmitReview(ctx context.Context, doer *user_model.User, gitRepo *git.Repository, issue *issues_model.Issue, reviewType issues_model.ReviewType, content, commitID string, attachmentUUIDs []string, labelVotes ...map[int64]int) (*issues_model.Review, *issues_model.Comment, error) {
	if err := checkCanReview(ctx, doer, issue); err != nil {
		return nil, nil, err
	}
	var votes []*issues_model.ReviewLabelVote
	if len(labelVotes) > 0 && len(labelVotes[0]) > 0 {
		if reviewType == issues_model.ReviewTypePending {
			return nil, nil, issues_model.ReviewLabelVoteError{Err: util.NewInvalidArgumentErrorf("a pending review can't vote on review labels: vote when you submit it")}
		}
		var err error
		if votes, err = issues_model.CheckReviewLabelVotes(ctx, doer, issue, labelVotes[0]); err != nil {
			return nil, nil, err
		}
	}

	if err := issue.LoadPullRequest(ctx); err != nil {
		return nil, nil, err
	}

	pr := issue.PullRequest
	headCommitID, err := gitRepo.GetRefCommitID(pr.GetGitRefName())
	if err != nil {
		return nil, nil, err
	}
	if commitID, err = reviewCommit(ctx, gitRepo, pr.BaseRepoID, headCommitID, commitID); err != nil {
		return nil, nil, err
	}
	if len(votes) > 0 {
		// a vote is for the commit the review names, which must be the head: a vote for another commit would count
		// as if given for the head (or survive a reset on push)
		if head, err := issues_model.PullHeadCommitID(ctx, pr); err != nil && !git.IsErrNotExist(err) {
			return nil, nil, err
		} else if head == "" || head != commitID {
			return nil, nil, issues_model.ReviewLabelVoteError{Err: util.NewInvalidArgumentErrorf("review label votes are given for the head commit of the pull request")}
		}
	}
	var stale bool
	if reviewType != issues_model.ReviewTypeApprove && reviewType != issues_model.ReviewTypeReject {
		stale = false
	} else {
		if headCommitID == commitID {
			stale = false
		} else {
			testPatchCtx, err := getTestPatchCtx(ctx, pr, true)
			defer testPatchCtx.close()
			if err != nil {
				return nil, nil, err
			}

			// the reviewed commit's diff and the head's, each from its merge base with the base branch
			reviewedMergeBase, err := testPatchCtx.gitRepo.GetMergeBaseSimple(testPatchCtx.baseRev, commitID)
			if err != nil {
				return nil, nil, fmt.Errorf("GetMergeBaseSimple: %w", err)
			}
			headMergeBase, err := testPatchCtx.gitRepo.GetMergeBaseSimple(testPatchCtx.baseRev, headCommitID)
			if err != nil {
				return nil, nil, fmt.Errorf("GetMergeBaseSimple: %w", err)
			}
			stale, err = testPatchCtx.gitRepo.CheckIfDiffDiffers(reviewedMergeBase, commitID, headMergeBase, headCommitID, testPatchCtx.env)
			if err != nil {
				return nil, nil, fmt.Errorf("CheckIfDiffDiffers: %w", err)
			}
		}
	}

	review, comm, err := issues_model.SubmitReview(ctx, doer, issue, reviewType, content, commitID, reviewMergeBase(ctx, pr), stale, attachmentUUIDs, votes...)
	if err != nil {
		return nil, nil, err
	}
	if len(votes) > 0 {
		// hardening: a push that moved the head while the votes were stored may have missed them, so they get the
		// same marking again against the head as it is now (the check above read a cached head)
		if head, err := git.GetFullCommitID(ctx, pr.BaseRepo.RepoPath(), pr.GetGitRefName()); err != nil || head != commitID {
			if pr, err := issues_model.GetPullRequestByID(ctx, pr.ID); err != nil {
				log.Error("GetPullRequestByID: %v", err)
			} else {
				dismissOnUpdate(ctx, doer, pr, nil, pr.MergeBase, "", nil, true, false)
			}
		}
	}

	mentions, err := issues_model.FindAndUpdateIssueMentions(ctx, issue, doer, comm.Content)
	if err != nil {
		return nil, nil, err
	}

	notify_service.PullRequestReview(ctx, pr, review, comm, mentions)

	for _, lines := range review.CodeComments {
		for _, comments := range lines {
			for _, codeComment := range comments {
				mentions, err := issues_model.FindAndUpdateIssueMentions(ctx, issue, doer, codeComment.Content)
				if err != nil {
					return nil, nil, err
				}
				notify_service.PullRequestCodeComment(ctx, pr, codeComment, mentions)
			}
		}
	}

	return review, comm, nil
}

// DismissApprovalReviews dismiss all approval reviews because of new commits
func DismissApprovalReviews(ctx context.Context, doer *user_model.User, pull *issues_model.PullRequest) error {
	return dismissApprovals(ctx, doer, pull, optional.None[bool](), nil)
}

// dismissApprovalReviewsWhere dismisses the approvals of pull for which dismiss returns true.
func dismissApprovalReviewsWhere(ctx context.Context, doer *user_model.User, pull *issues_model.PullRequest, dismiss func(*issues_model.Review) bool) error {
	return dismissApprovals(ctx, doer, pull, optional.None[bool](), dismiss)
}

func dismissApprovals(ctx context.Context, doer *user_model.User, pull *issues_model.PullRequest, stale optional.Option[bool], dismiss func(*issues_model.Review) bool) error {
	reviews, err := issues_model.FindReviews(ctx, issues_model.FindReviewOptions{
		ListOptions: db.ListOptionsAll,
		IssueID:     pull.IssueID,
		Types:       []issues_model.ReviewType{issues_model.ReviewTypeApprove},
		Dismissed:   optional.Some(false),
		Stale:       stale,
	})
	if err != nil {
		return err
	}
	if dismiss != nil {
		reviews = slices.DeleteFunc(reviews, func(r *issues_model.Review) bool { return !dismiss(r) })
	}

	if err := reviews.LoadIssues(ctx); err != nil {
		return err
	}

	// Notify only after the commit: a notifier may write on another connection, which would wait for this
	// transaction's lock (immediate queues run the handler right away).
	comments := make([]*issues_model.Comment, 0, len(reviews))
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		for _, review := range reviews {
			if err := issues_model.DismissReview(ctx, review, true); err != nil {
				return err
			}

			comment, err := issues_model.CreateComment(ctx, &issues_model.CreateCommentOptions{
				Doer:     doer,
				Content:  "New commits pushed, approval review dismissed automatically according to repository settings",
				Type:     issues_model.CommentTypeDismissReview,
				ReviewID: review.ID,
				Issue:    review.Issue,
				Repo:     review.Issue.Repo,
			})
			if err != nil {
				return err
			}

			comment.Review = review
			comment.Poster = doer
			comment.Issue = review.Issue
			comments = append(comments, comment)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, comment := range comments {
		notify_service.PullReviewDismiss(ctx, doer, comment.Review, comment)
	}
	return nil
}

// checkMayDismissOrgVotes refuses a doer who is neither a site admin nor an acting owner of the organization to
// dismiss or restore votes on its review labels: a repository admin must not lift an organization's veto. The
// reviewer may dismiss their own reviews (they can take their votes back anyway).
func checkMayDismissOrgVotes(ctx context.Context, doer *user_model.User, review *issues_model.Review, isDismiss, dismissPriors bool) error {
	if doer.IsAdmin || doer.ID == review.ReviewerID {
		return nil
	}
	has, err := issues_model.HasOrgReviewLabelVotes(ctx, []int64{review.ID}, !isDismiss)
	if err == nil && !has && dismissPriors {
		var reviews issues_model.ReviewList
		if reviews, err = issues_model.FindReviews(ctx, issues_model.FindReviewOptions{IssueID: review.IssueID, ReviewerID: review.ReviewerID, Dismissed: optional.Some(false)}); err == nil {
			ids := make([]int64, 0, len(reviews))
			for _, r := range reviews {
				ids = append(ids, r.ID)
			}
			has, err = issues_model.HasOrgReviewLabelVotes(ctx, ids, false)
		}
	}
	if err != nil || !has {
		return err
	}
	if err := review.Issue.LoadRepo(ctx); err != nil {
		return err
	}
	if err := review.Issue.Repo.LoadOwner(ctx); err != nil {
		return err
	}
	if owner, err := organization.OrgFromUser(review.Issue.Repo.Owner).IsActingOwner(ctx, doer); err != nil || owner {
		return err
	}
	return util.NewPermissionDeniedErrorf("only an organization owner may dismiss votes on the organization's review labels")
}

// DismissReview dismissing stale review by repo admin
func DismissReview(ctx context.Context, reviewID, repoID int64, message string, doer *user_model.User, isDismiss, dismissPriors bool) (comment *issues_model.Comment, err error) {
	review, err := issues_model.GetReviewByID(ctx, reviewID)
	if err != nil {
		return nil, err
	}

	if review.Type != issues_model.ReviewTypeApprove && review.Type != issues_model.ReviewTypeReject {
		// a review that only votes on review labels is dismissed to clear its votes (e.g. the veto of an absent voter)
		if hasVotes, err := issues_model.HasReviewLabelVotes(ctx, review.ID); err != nil {
			return nil, err
		} else if !hasVotes || review.Type != issues_model.ReviewTypeComment {
			return nil, errors.New("not need to dismiss this review because it's type is not Approve or change request")
		}
	}

	// load data for notify
	if err := review.LoadAttributes(ctx); err != nil {
		return nil, err
	}

	// Check if the review's repoID is the one we're currently expecting.
	if review.Issue.RepoID != repoID {
		return nil, errors.New("reviews's repository is not the same as the one we expect")
	}

	issue := review.Issue

	if issue.IsClosed {
		return nil, ErrDismissRequestOnClosedPR{}
	}

	if issue.IsPull {
		if err := issue.LoadPullRequest(ctx); err != nil {
			return nil, err
		}
		if issue.PullRequest.HasMerged {
			return nil, ErrDismissRequestOnClosedPR{}
		}
	}

	if err := checkMayDismissOrgVotes(ctx, doer, review, isDismiss, dismissPriors); err != nil {
		return nil, err
	}

	// the review and its label votes are dismissed together: a dismissed review's votes count for nothing (an
	// automatic dismissal on push leaves them alone)
	if err := db.WithTx(ctx, func(ctx context.Context) error {
		if err := issues_model.DismissReview(ctx, review, isDismiss); err != nil {
			return err
		}
		if err := issues_model.SetReviewLabelVotesDismissed(ctx, []int64{review.ID}, isDismiss); err != nil {
			return err
		}
		if !dismissPriors {
			return nil
		}
		reviews, err := issues_model.FindReviews(ctx, issues_model.FindReviewOptions{
			IssueID:    review.IssueID,
			ReviewerID: review.ReviewerID,
			Dismissed:  optional.Some(false),
		})
		if err != nil {
			return err
		}
		for _, oldReview := range reviews {
			if err := issues_model.DismissReview(ctx, oldReview, true); err != nil {
				return err
			}
			if err := issues_model.SetReviewLabelVotesDismissed(ctx, []int64{oldReview.ID}, true); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}

	if !isDismiss {
		return nil, nil
	}

	if err := review.Issue.LoadAttributes(ctx); err != nil {
		return nil, err
	}

	comment, err = issues_model.CreateComment(ctx, &issues_model.CreateCommentOptions{
		Doer:     doer,
		Content:  message,
		Type:     issues_model.CommentTypeDismissReview,
		ReviewID: review.ID,
		Issue:    review.Issue,
		Repo:     review.Issue.Repo,
	})
	if err != nil {
		return nil, err
	}

	comment.Review = review
	comment.Poster = doer
	comment.Issue = review.Issue

	notify_service.PullReviewDismiss(ctx, doer, review, comment)

	return comment, nil
}
