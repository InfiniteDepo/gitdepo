// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"net/http"
	"strings"

	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/routers/api/v1/repo"
	"forgejo.org/services/context"
	"forgejo.org/services/forms"
	"forgejo.org/services/mergequeue"
	pull_service "forgejo.org/services/pull"
)

const exMergeVetoed = "com.atlassian.bitbucket.pull.PullRequestMergeVetoedException"

// MergeVeto is Bitbucket's RestRepositoryHookVeto.
type MergeVeto struct {
	SummaryMessage  string `json:"summaryMessage"`
	DetailedMessage string `json:"detailedMessage"`
}

// MergeStatus is Bitbucket's RestPullRequestMergeability.
type MergeStatus struct {
	CanMerge   bool         `json:"canMerge"`
	Conflicted bool         `json:"conflicted"`
	Outcome    string       `json:"outcome"`
	Vetoes     []*MergeVeto `json:"vetoes"`
}

// vetoSummary is the short title of a veto: its check, in words ("status_checks" is "Status checks").
func vetoSummary(check string) string {
	s := strings.ReplaceAll(check, "_", " ")
	if s == "" {
		return "Merge check"
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// mergeStatus computes whether the doer may merge the pull request of the request with style ("" for the base
// branch's default style), from the native merge checks.
func mergeStatus(ctx *context.APIContext, style repo_model.MergeStyle) (*MergeStatus, error) {
	pr := Pull(ctx)
	vetoes, err := pull_service.MergeVetoes(ctx, ctx.Doer(), &ctx.Repo().Permission, pr, style)
	if err != nil {
		return nil, err
	}
	out := &MergeStatus{
		CanMerge:   len(vetoes) == 0,
		Conflicted: pr.Status == issues_model.PullRequestStatusConflict,
		Outcome:    mergeOutcome(pr),
		Vetoes:     make([]*MergeVeto, 0, len(vetoes)),
	}
	for _, v := range vetoes {
		out.Vetoes = append(out.Vetoes, &MergeVeto{SummaryMessage: vetoSummary(v.Check), DetailedMessage: v.Message})
	}
	// a branch that requires the merge queue merges only through it, which this API doesn't offer
	if queueRule, err := mergequeue.Rule(ctx, pr); err != nil {
		return nil, err
	} else if queueRule != nil {
		out.Vetoes = append(out.Vetoes, &MergeVeto{
			SummaryMessage:  "Merge queue",
			DetailedMessage: "The target branch requires the merge queue: add the pull request to the queue in gitdepo.",
		})
		out.CanMerge = false
	}
	return out, nil
}

// GetMergeStatus answers whether the doer may merge the pull request, with every check that blocks it.
func GetMergeStatus(ctx *context.APIContext) {
	status, err := mergeStatus(ctx, "")
	if err != nil {
		serverError(ctx, "MergeVetoes", err)
		return
	}
	ctx.JSON(http.StatusOK, status)
}

// vetoed is Bitbucket's PullRequestMergeVetoedException.
type vetoed struct {
	ErrorMessage
	Conflicted bool         `json:"conflicted"`
	Vetoes     []*MergeVeto `json:"vetoes"`
}

// mergeRequest is Bitbucket's merge request body.
type mergeRequest struct {
	Version    *int64 `json:"version"`
	StrategyID string `json:"strategyId"`
	Message    string `json:"message"`
}

// MergePullRequest merges the pull request through the native merge, with the strategy `strategyId` (the base
// branch's default style if left out); a merge the checks refuse answers 409 with the vetoes, a stale `version` 409.
func MergePullRequest(ctx *context.APIContext) {
	var req mergeRequest
	if !readOptionalJSON(ctx, &req) {
		return
	}
	version, ok := formVersion(ctx, req.Version)
	if !ok {
		return
	}
	pr := Pull(ctx)
	var style repo_model.MergeStyle
	if req.StrategyID != "" {
		var err error
		if style, err = pull_service.MergeStyleOfBitbucketStrategy(req.StrategyID); err != nil {
			ctx.Error(http.StatusBadRequest, "", err.Error())
			return
		}
	} else {
		policy, err := pull_service.MergeStylesOf(ctx, ctx.Repo().Repository, pr.BaseBranch)
		if err != nil {
			serverError(ctx, "MergeStylesOf", err)
			return
		}
		style = policy.Default
	}
	if pr.HasMerged || pr.Issue.IsClosed {
		writeError(ctx, http.StatusConflict, exIllegalPullState, "The pull request is not open.")
		return
	}
	status, err := mergeStatus(ctx, style)
	if err != nil {
		serverError(ctx, "MergeVetoes", err)
		return
	}
	if !status.CanMerge {
		getState(ctx.Req.Context()).shaped = true
		e := vetoed{ErrorMessage: ErrorMessage{
			Message: "Merging the pull request has been vetoed.", ExceptionName: exMergeVetoed,
		}, Conflicted: status.Conflicted, Vetoes: status.Vetoes}
		ctx.JSON(http.StatusConflict, map[string][]vetoed{"errors": {e}})
		return
	}
	release, ok := claimVersion(ctx, version)
	if !ok {
		return
	}
	defer release()
	form := &forms.MergePullRequestForm{Do: string(style)}
	title, body, _ := strings.Cut(strings.TrimSpace(req.Message), "\n")
	form.MergeTitleField, form.MergeMessageField = strings.TrimSpace(title), strings.TrimSpace(body)
	if repo.MergePull(ctx, pr, form) {
		answerPull(ctx, http.StatusOK)
	}
}
