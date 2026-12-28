// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package codescan takes SARIF uploads and changes the state of code scanning alerts.
package codescan

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	audit_model "forgejo.org/models/audit"
	codescan_model "forgejo.org/models/codescan"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/util"
)

// ErrConflict is a state change the alert's state doesn't allow (reopening an alert that isn't dismissed).
var ErrConflict = errors.New("the alert is not in a state that allows this change")

var (
	commitPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	refPattern    = regexp.MustCompile(`^refs/(?:heads/.+|tags/.+|pull/[0-9]+/head)$`)
)

// ValidRef tells whether ref is text a ref of an analysis can be: at most 255 bytes of valid UTF-8 without control
// characters. Any other value is refused (hardening): it is never stored and never searched for.
func ValidRef(ref string) bool {
	return len(ref) <= 255 && utf8.ValidString(ref) && !strings.ContainsFunc(ref, unicode.IsControl)
}

// UploadOptions are the fields of a SARIF upload, as GitHub's API names them.
type UploadOptions struct {
	CommitSHA   string
	Ref         string
	SARIF       string // gzip, then base64
	CheckoutURI string
	// RunRef, when set, is the only ref the upload may name: the ref of the Actions run whose job token uploads
	RunRef string
}

// Upload stores the runs of a SARIF upload as analyses, one per tool and category, and updates the alerts. The ref
// must be a branch, tag or pull request ref and the commit must be in the repository. Uploads of a repository are
// serialized by a global lock, and all runs of an upload are stored in one transaction.
func Upload(ctx context.Context, repo *repo_model.Repository, doer *user_model.User, opts UploadOptions) ([]*codescan_model.Analysis, error) {
	if !commitPattern.MatchString(opts.CommitSHA) {
		return nil, util.NewInvalidArgumentErrorf("commit_sha must be a full commit ID")
	}
	if !ValidRef(opts.Ref) || !refPattern.MatchString(opts.Ref) || !git.IsValidRefPattern(opts.Ref) {
		return nil, util.NewInvalidArgumentErrorf("ref must be refs/heads/<branch>, refs/tags/<tag> or refs/pull/<number>/head")
	}
	if opts.RunRef != "" && opts.Ref != opts.RunRef {
		return nil, util.NewInvalidArgumentErrorf("a job token uploads only for the ref of its run")
	}
	if len(opts.CheckoutURI) > 4096 {
		return nil, util.NewInvalidArgumentErrorf("checkout_uri is too long")
	}
	data, err := DecodeSARIF(opts.SARIF)
	if err != nil {
		return nil, err
	}
	runs, err := ParseSARIF(data, opts.CheckoutURI)
	if err != nil {
		return nil, err
	}
	gitRepo, err := gitrepo.OpenRepository(ctx, repo)
	if err != nil {
		return nil, err
	}
	err = checkCommitOnRef(gitRepo, opts.CommitSHA, opts.Ref)
	gitRepo.Close()
	if err != nil {
		return nil, err
	}

	held, release, err := lockRepo(ctx, repo.ID)
	if err != nil {
		return nil, err
	}
	defer release()
	analyses := make([]*codescan_model.Analysis, 0, len(runs))
	return analyses, db.WithTx(held, func(ctx context.Context) error {
		for _, run := range runs {
			a := &codescan_model.Analysis{
				RepoID: repo.ID, AnalysisKey: codescan_model.AnalysisKey(run.ToolName, opts.Ref, run.Category),
				ToolName: run.ToolName, ToolVersion: run.ToolVersion, Ref: opts.Ref, Category: run.Category,
				CommitSHA: opts.CommitSHA, ResultsCount: len(run.Findings), UploaderID: doer.ID,
			}
			res, err := codescan_model.ApplyAnalysis(ctx, a, run.Findings)
			if err != nil {
				return err
			}
			analyses = append(analyses, a)
			if err := repo_model.RecordRepoTarget(ctx, repo, audit_model.Event{
				Action: "repo.code_scanning.uploaded", TargetType: "code_scanning_analysis", TargetID: a.ID, TargetName: a.ToolName,
				Data: map[string]any{"tool": a.ToolName, "ref": a.Ref, "category": a.Category, "commit": a.CommitSHA, "results": a.ResultsCount, "new": res.New, "fixed": res.Fixed, "reopened": res.Reopened},
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// Dismiss dismisses an alert with one of DismissReasons and an optional comment.
func Dismiss(ctx context.Context, repo *repo_model.Repository, doer *user_model.User, index int64, reason, comment string) (*codescan_model.Alert, error) {
	comment = strings.TrimSpace(text(comment, 4*codescan_model.MaxCommentRunes+3))
	if !slices.Contains(codescan_model.DismissReasons, reason) {
		return nil, util.NewInvalidArgumentErrorf("invalid dismissal reason")
	}
	if utf8.RuneCountInString(comment) > codescan_model.MaxCommentRunes {
		return nil, util.NewInvalidArgumentErrorf("the comment is longer than %d characters", codescan_model.MaxCommentRunes)
	}
	return change(ctx, repo, index, true, func(ctx context.Context) (*codescan_model.Alert, error) {
		return codescan_model.DismissAlert(ctx, repo.ID, index, reason, comment, doer.ID)
	}, reason, comment)
}

// Reopen reopens a dismissed alert; it becomes open, or fixed if no analysis reports it any more.
func Reopen(ctx context.Context, repo *repo_model.Repository, index int64) (*codescan_model.Alert, error) {
	return change(ctx, repo, index, false, func(ctx context.Context) (*codescan_model.Alert, error) {
		return codescan_model.ReopenAlert(ctx, repo.ID, index)
	}, "", "")
}

// change runs a state change and records it in the audit log, in one transaction (a failed record fails the change).
func change(ctx context.Context, repo *repo_model.Repository, index int64, dismiss bool, do func(context.Context) (*codescan_model.Alert, error), reason, comment string) (*codescan_model.Alert, error) {
	// under the uploads' lock, so an upload never works from a state a change replaces
	held, release, err := lockRepo(ctx, repo.ID)
	if err != nil {
		return nil, err
	}
	defer release()
	var after *codescan_model.Alert
	err = db.WithTx(held, func(ctx context.Context) error {
		before, err := do(ctx)
		if err != nil {
			return err
		}
		if after, err = codescan_model.GetAlert(ctx, repo.ID, index); err != nil {
			return err
		}
		data := map[string]any{"index": before.Index, "tool": before.ToolName, "rule": before.RuleID, "path": before.Path, "previous_state": before.State, "state": after.State}
		if dismiss {
			data["reason"], data["comment"] = reason, comment
		}
		if before.DismissedReason != "" {
			data["previous_reason"] = before.DismissedReason
		}
		// the action keys are literals: TestActionCatalog finds them in the code
		ev := audit_model.Event{Action: "repo.code_scanning_alert.reopened", TargetType: "code_scanning_alert", TargetID: before.ID, TargetName: before.RuleID, Data: data}
		if dismiss {
			ev.Action = "repo.code_scanning_alert.dismissed"
		}
		return repo_model.RecordRepoTarget(ctx, repo, ev)
	})
	switch {
	case errors.Is(err, codescan_model.ErrAlertNotExist):
		return nil, util.ErrNotExist
	case errors.Is(err, codescan_model.ErrAlertState):
		return nil, ErrConflict
	case err != nil:
		return nil, err
	}
	return after, nil
}

func lockRepo(ctx context.Context, repoID int64) (context.Context, func(), error) {
	return globallock.Lock(ctx, "code_scanning_"+strconv.FormatInt(repoID, 10))
}

// checkCommitOnRef refuses a commit that the ref doesn't hold (its tip or an ancestor): an analysis of a ref fixes the
// alerts it doesn't report, so it must be an analysis of that ref's code.
func checkCommitOnRef(gitRepo *git.Repository, commitSHA, ref string) error {
	tipID, err := gitRepo.GetRefCommitID(ref + "^{commit}") // the commit of an annotated tag
	if err != nil {
		if git.IsErrNotExist(err) {
			return util.NewInvalidArgumentErrorf("ref does not exist in the repository")
		}
		return err
	}
	if tipID == commitSHA {
		return nil
	}
	id, err := git.NewIDFromString(commitSHA)
	if err != nil || !gitRepo.IsCommitExist(commitSHA) {
		return util.NewInvalidArgumentErrorf("commit_sha is not a commit of the repository")
	}
	tip, err := gitRepo.GetCommit(tipID)
	if err != nil {
		return err
	}
	on, err := tip.HasPreviousCommit(id)
	if err != nil {
		return err
	}
	if !on {
		return util.NewInvalidArgumentErrorf("commit_sha is not on ref")
	}
	return nil
}
