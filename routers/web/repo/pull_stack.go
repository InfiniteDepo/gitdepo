// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	stdCtx "context"
	"errors"
	"html/template"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"forgejo.org/models"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	pull_model "forgejo.org/models/pull"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/templates"
	"forgejo.org/modules/util"
	"forgejo.org/modules/web"
	"forgejo.org/services/branchworkflow"
	"forgejo.org/services/context"
	"forgejo.org/services/forms"
	"forgejo.org/services/mergequeue"
	pull_service "forgejo.org/services/pull"
	repo_service "forgejo.org/services/repository"
)

// stackState is a review or check state of a pull request of a stack, in words and an icon, never by colour only.
type stackState struct {
	Text  template.HTML
	Icon  string
	Class string
}

// stackRow is a pull request of the stack panel.
type stackRow struct {
	Index        int64
	Title        string
	Link         string
	Indent       bool      // it has a sibling: the stack branches here
	AlsoOn       *stackRow // the pull request its branch is also stacked on, for the later siblings
	Current      bool
	Commits      int64
	HeadCommitID string
	Review       stackState
	Check        stackState
	Conflict     bool
	Block        string // what the merge would refuse: "conflict", "required_workflows", "checks_pending", "checks_failed", "review" or ""
	Warn         string // what the merge allows but the viewer should know: "checks", "review" or ""
}

type stackStyle struct {
	Value string
	Text  template.HTML
}

// stackView is the stack panel and the merge stack part of the merge box.
type stackView struct {
	Rows      []*stackRow
	Base      string
	Truncated bool

	Parent        *stackRow   // the pull request this one is based on, nil if it is the bottom
	Chain         []*stackRow // the pull requests merged by Merge stack, bottom first, this one last
	CanRestack    bool        // the viewer may restack the chain and some pull request of it needs it
	ChainLinks    template.HTML
	CanMerge      bool          // the viewer may merge the stack
	MergeQueue    bool          // the base requires the merge queue: Merge stack adds the stack to it
	Queued        bool          // this pull request is in the merge queue already
	TooLong       bool          // the chain is longer than one merge takes
	MaxMerge      int           // the most pull requests one merge takes
	Blocked       template.HTML // why Merge stack is disabled
	Warnings      []template.HTML
	Children      template.HTML // links of the other open pull requests that move onto the base
	ChildrenCount int
	Styles        []stackStyle
	DefaultStyle  string
	StyleRules    string // the branch rules that limit the styles, "" if none does
	DeleteDefault bool
	DeleteForced  bool
	Deletable     int // the branches of the merged pull requests that are deleted after the merge
	Kept          int // the ones that are not: in a fork, of an AGit pull request, or kept by the branching model, a protection rule or the repository
}

func stackReviewState(ctx *context.Context, review string) stackState {
	switch review {
	case pull_service.StackReviewApproved:
		return stackState{ctx.Tr("repo.pulls.stack.review.approved"), "octicon-check", "green"}
	case pull_service.StackReviewChangesRequested:
		return stackState{ctx.Tr("repo.pulls.stack.review.changes_requested"), "octicon-x", "red"}
	}
	return stackState{ctx.Tr("repo.pulls.stack.review.pending"), "octicon-circle", "grey"}
}

func stackCheckState(ctx *context.Context, check api.CommitStatusState) stackState {
	switch check {
	case api.CommitStatusSuccess:
		return stackState{ctx.Tr("repo.pulls.stack.check.success"), "octicon-dot-fill", "green"}
	case api.CommitStatusPending:
		return stackState{ctx.Tr("repo.pulls.stack.check.pending"), "octicon-dot-fill", "yellow"}
	case api.CommitStatusFailure:
		return stackState{ctx.Tr("repo.pulls.stack.check.failure"), "octicon-x", "red"}
	case api.CommitStatusError:
		return stackState{ctx.Tr("repo.pulls.stack.check.error"), "octicon-x", "red"}
	case api.CommitStatusWarning:
		return stackState{ctx.Tr("repo.pulls.stack.check.warning"), "octicon-dot-fill", "yellow"}
	}
	return stackState{ctx.Tr("repo.pulls.stack.check.none"), "octicon-circle", "grey"}
}

// prepareStack sets the data of the stack panel and of Merge stack for the open pull request pull. allowMerge is
// whether the viewer may merge it.
func prepareStack(ctx *context.Context, pull *issues_model.PullRequest, allowMerge bool) {
	if pull.HasMerged || pull.Issue.IsClosed {
		return
	}
	stack, err := pull_service.GetStack(ctx, pull)
	if err != nil {
		ctx.ServerError("GetStack", err)
		return
	}
	if len(stack.Entries) == 0 {
		return
	}
	statuses, err := pull_service.StackStatuses(ctx, ctx.Repo.Repository, ctx.Repo.GitRepo, stack)
	if err != nil {
		ctx.ServerError("StackStatuses", err)
		return
	}

	view := &stackView{Base: stack.BaseBranch, Truncated: stack.Truncated, Rows: make([]*stackRow, len(stack.Entries))}
	current := 0
	siblings := map[int64]int{} // pull requests by the index of their parent
	for _, e := range stack.Entries {
		siblings[e.ParentIndex]++
	}
	for i, e := range stack.Entries {
		st := statuses[e.PR.ID]
		row := &stackRow{
			Index:        e.PR.Index,
			Title:        e.PR.Issue.Title,
			Link:         e.PR.Issue.Link(),
			Indent:       e.ParentIndex != 0 && siblings[e.ParentIndex] > 1,
			Current:      e.PR.ID == pull.ID,
			Commits:      int64(e.PR.CommitsAhead),
			HeadCommitID: st.HeadCommitID,
			Review:       stackReviewState(ctx, st.Review),
			Check:        stackCheckState(ctx, st.Check),
			Conflict:     e.PR.Status == issues_model.PullRequestStatusConflict,
		}
		// like the merge: a check or a rejection the rules of the base don't act on is a warning only
		switch {
		case row.Conflict:
			row.Block = "conflict"
		case st.OneAtATime:
			row.Block = "required_workflows"
		case st.RequiredCheck != "" && st.RequiredCheck.IsPending():
			row.Block = "checks_pending"
		case st.RequiredCheck != "" && !st.RequiredCheck.IsSuccess():
			row.Block = "checks_failed"
		case st.ReviewBlocks:
			row.Block = "review"
		case st.Check == api.CommitStatusFailure || st.Check == api.CommitStatusError:
			row.Warn = "checks"
		case st.Review == pull_service.StackReviewChangesRequested:
			row.Warn = "review"
		}
		view.Rows[i] = row
		if row.Current {
			current = i
		}
	}
	rowsByIndex := make(map[int64]*stackRow, len(view.Rows))
	for _, row := range view.Rows {
		rowsByIndex[row.Index] = row
	}
	firstChild := map[int64]bool{}
	for i, e := range stack.Entries {
		if row := view.Rows[i]; row.Indent {
			if firstChild[e.ParentIndex] {
				row.AlsoOn = rowsByIndex[e.ParentIndex]
			}
			firstChild[e.ParentIndex] = true
		}
	}
	view.Parent = rowsByIndex[stack.Entries[current].ParentIndex]
	view.Chain = view.Rows[:current+1]
	ctx.Data["Stack"] = view
	if ctx.Doer != nil && !ctx.Repo.WritesLocked() && !ctx.Repo.Repository.IsArchived && len(view.Chain) <= pull_service.MaxMergeStackSize {
		if view.CanRestack, err = canRestackChain(ctx, stack.Entries[:current+1]); err != nil {
			ctx.ServerError("canRestackChain", err)
			return
		}
	}
	if view.Parent == nil {
		return
	}

	chainIndexes := make([]int64, len(view.Chain))
	for i, row := range view.Chain {
		chainIndexes[i] = row.Index
	}
	view.ChainLinks = stackLinks(ctx, chainIndexes)
	view.MaxMerge = pull_service.MaxMergeStackSize
	view.TooLong = len(view.Chain) > view.MaxMerge
	// required workflows of the base run for a pull request only once it targets the base: no state of the rows changes that
	if slices.ContainsFunc(view.Chain, func(row *stackRow) bool { return row.Block == "required_workflows" }) {
		view.Blocked = ctx.Tr("repo.pulls.stack.blocked_required_workflows")
	}
	for _, row := range view.Chain {
		if view.Blocked != "" {
			break
		}
		link := stackLink(ctx, row.Index)
		switch row.Block {
		case "conflict":
			view.Blocked = ctx.Tr("repo.pulls.stack.blocked_conflict", link)
		case "checks_pending":
			view.Blocked = ctx.Tr("repo.pulls.stack.blocked_checks_pending", link)
		case "checks_failed":
			view.Blocked = ctx.Tr("repo.pulls.stack.blocked_checks", link)
		case "review":
			view.Blocked = ctx.Tr("repo.pulls.stack.blocked_review", link)
		}
		switch row.Warn {
		case "checks":
			view.Warnings = append(view.Warnings, ctx.Tr("repo.pulls.stack.warn_checks", link))
		case "review":
			view.Warnings = append(view.Warnings, ctx.Tr("repo.pulls.stack.warn_review", link))
		}
		if view.Blocked != "" {
			break
		}
	}

	// the styles every pull request of the stack may use: the intersection over the rules of the base of each
	// (the server checks each pull request again when merging)
	policy, err := pull_service.MergeStylesOf(ctx, ctx.Repo.Repository, stack.BaseBranch)
	if err != nil {
		ctx.ServerError("MergeStylesOf", err)
		return
	}
	rules, err := git_model.GetMatchedProtectedBranchRules(ctx, ctx.Repo.Repository.ID, stack.BaseBranch)
	if err != nil {
		ctx.ServerError("GetMatchedProtectedBranchRules", err)
		return
	}
	queueRule := git_model.MergeQueueRule(rules)
	view.MergeQueue = queueRule != nil
	for _, s := range []stackStyle{
		{string(repo_model.MergeStyleMerge), ctx.Tr("repo.pulls.merge_pull_request")},
		{string(repo_model.MergeStyleRebase), ctx.Tr("repo.pulls.rebase_merge_pull_request")},
		{string(repo_model.MergeStyleRebaseMerge), ctx.Tr("repo.pulls.rebase_merge_commit_pull_request")},
		{string(repo_model.MergeStyleSquash), ctx.Tr("repo.pulls.squash_merge_pull_request")},
		{string(repo_model.MergeStyleFastForwardOnly), ctx.Tr("repo.pulls.fast_forward_only_merge_pull_request")},
	} {
		style := repo_model.MergeStyle(s.Value)
		switch {
		case !policy.Allows(style):
		case queueRule != nil && (style == repo_model.MergeStyleFastForwardOnly || // can't be combined with the entries ahead
			queueRule.MergeQueueMergeStyle != "" && string(style) != queueRule.MergeQueueMergeStyle):
		default:
			view.Styles = append(view.Styles, s)
		}
	}
	view.DefaultStyle = string(policy.Default)
	view.StyleRules = policy.RulesText()
	view.DeleteDefault, _ = ctx.Data["DefaultDeleteBranchAfterMerge"].(bool)
	view.DeleteForced, _ = ctx.Data["DeleteBranchForced"].(bool)
	// the same decision as after the merge: only branches that DeleteBranchAfterMerge would delete are counted
	kept, err := branchworkflow.NewKeptChecker(ctx, ctx.Repo.Repository, false)
	if err != nil {
		ctx.ServerError("NewKeptChecker", err)
		return
	}
	for _, e := range stack.Entries[:current+1] {
		if e.PR.HeadRepoID == e.PR.BaseRepoID && e.PR.Flow != issues_model.PullRequestFlowAGit && kept.Reason(e.PR.HeadBranch) == "" {
			view.Deletable++
		} else {
			view.Kept++
		}
	}
	if view.MergeQueue {
		e, err := pull_model.GetMergeQueueEntryByPullID(ctx, pull.ID)
		if err != nil {
			ctx.ServerError("GetMergeQueueEntryByPullID", err)
			return
		}
		view.Queued = e != nil
	}
	view.CanMerge = allowMerge && !view.Queued && !ctx.Repo.WritesLocked() && len(view.Styles) > 0
	if view.CanMerge && !view.MergeQueue && !view.TooLong && view.Blocked == "" {
		prepareStackChildren(ctx, view, stack, current)
	}
}

// canRestackChain reports whether some pull request of chain needs a restack and the viewer may rewrite the head
// branch of each one that does: the bottom one if it still carries commits of a merged former parent, the others if
// their parent has commits they lack.
func canRestackChain(ctx *context.Context, chain []*pull_service.StackEntry) (bool, error) {
	needed := false
	for i, e := range chain {
		needs := i > 0 && e.PR.CommitsBehind > 0
		if i == 0 {
			head, err := pull_service.FormerParentHead(ctx, ctx.Repo.GitRepo, e.PR)
			if err != nil {
				return false, err
			}
			needs = head != ""
		}
		if !needs {
			continue
		}
		if ok, err := pull_service.CanRestack(ctx, ctx.Doer, e.PR); err != nil || !ok {
			return false, err
		}
		needed = true
	}
	return needed, nil
}

// maxStackChildren is the most pull requests the merge dialog lists by name.
const maxStackChildren = 20

// prepareStackChildren sets the other open pull requests that Merge stack moves onto the base: the ones based on the
// head branch of a pull request it merges, whether the panel shows them or not.
func prepareStackChildren(ctx *context.Context, view *stackView, stack *pull_service.Stack, current int) {
	chain := stack.Entries[:current+1]
	heads := make([]string, 0, len(chain))
	for _, e := range chain {
		if e.PR.CanBeStackParent() {
			heads = append(heads, e.PR.HeadBranch)
		}
	}
	prs, err := issues_model.GetUnmergedPullRequestsByBranches(ctx, ctx.Repo.Repository.ID, heads)
	if err != nil {
		ctx.ServerError("GetUnmergedPullRequestsByBranches", err)
		return
	}
	slices.SortFunc(prs, func(a, b *issues_model.PullRequest) int { return int(a.Index - b.Index) })
	var links []template.HTML
	for _, q := range prs {
		if !slices.Contains(heads, q.BaseBranch) || slices.ContainsFunc(chain, func(e *pull_service.StackEntry) bool { return e.PR.ID == q.ID }) {
			continue
		}
		view.ChildrenCount++
		if len(links) < maxStackChildren {
			links = append(links, stackLink(ctx, q.Index))
		}
	}
	if len(links) > 0 {
		sep := template.HTML(", ")
		view.Children = links[0]
		for _, l := range links[1:] {
			view.Children = templates.HTMLFormat("%s%s%s", view.Children, sep, l)
		}
		if view.ChildrenCount > len(links) {
			view.Children = templates.HTMLFormat("%s %s", view.Children, ctx.Tr("repo.pulls.stack.and_more", view.ChildrenCount-len(links)))
		}
	}
}

// stackLink returns a link to the pull request with the index in the repository.
func stackLink(ctx *context.Context, index int64) template.HTML {
	return templates.HTMLFormat(`<a href="%s/pulls/%d">#%d</a>`, ctx.Repo.RepoLink, index, index)
}

// stackLinks returns links to the pull requests with the indexes, as in "#1, #2 and #3".
func stackLinks(ctx *context.Context, indexes []int64) template.HTML {
	var out template.HTML
	for i, index := range indexes {
		switch {
		case i == 0:
			out = stackLink(ctx, index)
		case i == len(indexes)-1:
			out = templates.HTMLFormat("%s %s %s", out, ctx.Tr("repo.pulls.stack.and"), stackLink(ctx, index))
		default:
			out = templates.HTMLFormat("%s, %s", out, stackLink(ctx, index))
		}
	}
	return out
}

// lowerFirst returns s with its first letter in lower case, to follow a colon.
func lowerFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	return string(unicode.ToLower(r)) + s[n:]
}

// stackCause returns why the cause of a failed Merge stack is a failure, and whether it stands for itself: it is not
// about the pull request that stopped the merge but about the stack as a whole.
func stackCause(ctx *context.Context, issue *issues_model.Issue, stopped int64, merged int, cause error) (reason any, alone, ok bool) {
	var disallowed models.ErrDisallowedToMerge
	var restackConflict pull_service.ErrRestackConflict
	switch {
	case errors.Is(cause, pull_service.ErrStackRestacked):
		return ctx.Tr("repo.pulls.stack.restacked_stop"), false, true
	case errors.As(cause, &restackConflict):
		return ctx.Tr("repo.pulls.stack.restack_conflict", restackConflict.CommitSHA), false, true
	case errors.Is(cause, pull_service.ErrRestackRefused):
		return ctx.Tr("repo.pulls.stack.restack_refused"), false, true
	case errors.Is(cause, pull_service.ErrNotMergeableState):
		return ctx.Tr("repo.pulls.stack.not_mergeable"), false, true
	case errors.As(cause, &disallowed) && disallowed.Reason != "": // without a reason it is the viewer who may not merge
		return ctx.Tr("repo.pulls.stack.disallowed", lowerFirst(disallowed.Reason)), false, true
	case errors.Is(cause, pull_service.ErrIsChecking):
		return ctx.Tr("repo.pulls.stack.checking"), false, true
	case repo_model.IsErrSwitchingStorage(cause):
		if refusal, _ := errors.AsType[repo_model.ErrSwitchingStorage](cause); refusal.ReadOnly {
			return ctx.Tr("repo.read_only_move"), true, true
		}
		return ctx.Tr("repo.switching_storage"), true, true
	}
	if message, ok := mergeCheckMessage(ctx, issue, cause); ok {
		return message, false, true
	}
	switch {
	case errors.Is(cause, pull_service.ErrStackChanged):
		return ctx.Tr("repo.pulls.stack.changed"), true, true
	case errors.Is(cause, pull_service.ErrStackRequiredWorkflows):
		return ctx.Tr("repo.pulls.stack.required_workflows"), true, true
	case errors.Is(cause, pull_service.ErrStackTooLong):
		return ctx.Tr("repo.pulls.stack.too_long"), true, true
	case errors.Is(cause, mergequeue.ErrNotRequired):
		return ctx.Tr("repo.pulls.stack.merge_queue_gone"), true, true
	case errors.As(cause, &pull_model.ErrAlreadyInMergeQueue{}):
		return ctx.Tr("repo.pulls.merge_queue.already_queued"), false, true
	case errors.Is(cause, pull_service.ErrStackBaseIsHead):
		return ctx.Tr("repo.pulls.stack.base_is_head"), false, true
	case issues_model.IsErrPullRequestAlreadyExists(cause):
		return ctx.Tr("repo.pulls.stack.already_exists"), false, true
	case models.IsErrSHADoesNotMatch(cause):
		if merged == 0 {
			return ctx.Tr("repo.pulls.stack.head_changed", stackLink(ctx, stopped)), true, true
		}
		return ctx.Tr("repo.pulls.head_out_of_date"), false, true
	case models.IsErrInvalidMergeStyle(cause):
		return mergeStyleMessage(ctx, cause), false, true
	case models.IsErrMergeConflicts(cause):
		return ctx.Tr("repo.pulls.merge_conflict"), false, true
	case models.IsErrRebaseConflicts(cause):
		return ctx.Tr("repo.pulls.rebase_conflict", cause.(models.ErrRebaseConflicts).CommitSHA), false, true
	case models.IsErrMergeUnrelatedHistories(cause):
		return ctx.Tr("repo.pulls.unrelated_histories"), false, true
	case models.IsErrPullRequestHasMerged(cause):
		return ctx.Tr("repo.pulls.has_merged"), false, true
	case git.IsErrPushOutOfDate(cause):
		return ctx.Tr("repo.pulls.merge_out_of_date"), false, true
	case git.IsErrPushRejected(cause):
		return ctx.Tr("repo.pulls.push_rejected"), false, true
	}
	return nil, false, false
}

// MergeStack merges the pull requests of the stack of a pull request, from the bottom up to it.
func MergeStack(ctx *context.Context) {
	form := web.GetForm(ctx).(*forms.MergeStackForm)
	issue, ok := getPullInfo(ctx)
	if !ok {
		return
	}
	pr := issue.PullRequest
	pr.Issue = issue
	pr.Issue.Repo = ctx.Repo.Repository

	heads := parseStackHeads(form.Heads)
	merged, mergeErr := pull_service.MergeStack(ctx, ctx.Doer, &ctx.Repo.Permission, pr, repo_model.MergeStyle(form.Do), heads)
	if errors.Is(mergeErr, pull_service.ErrStackMergeQueue) { // refused before anything was merged
		queueStack(ctx, form, issue, heads)
		return
	}

	// If the HTTP request is cancelled by the user agent, don't stop work: the pull requests are merged.
	workCtx, cancelWorkCtx := stdCtx.WithTimeout(stdCtx.WithoutCancel(ctx), time.Duration(setting.Git.Timeout.Default)*time.Second)
	defer cancelWorkCtx()

	base := ""
	if len(merged) > 0 {
		alwaysDelete, err := branchworkflow.IsAlways(workCtx, ctx.Repo.Repository)
		if err != nil {
			ctx.ServerError("IsAlways", err)
			return
		}
		var kept []string
		for _, index := range merged {
			mpr, err := issues_model.GetPullRequestByIndex(workCtx, ctx.Repo.Repository.ID, index)
			if err == nil {
				err = mpr.LoadIssue(workCtx)
			}
			if err == nil {
				err = mpr.LoadHeadRepo(workCtx)
			}
			if err == nil {
				err = mpr.LoadBaseRepo(workCtx)
			}
			if err != nil {
				ctx.ServerError("GetPullRequestByIndex", err)
				return
			}
			base = mpr.BaseBranch
			if err := stopTimerIfAvailable(workCtx, ctx.Doer, mpr.Issue); err != nil {
				ctx.ServerError("stopTimerIfAvailable", err)
				return
			}
			if !form.DeleteBranchAfterMerge && !alwaysDelete {
				continue
			}
			headRepo := ctx.Repo.GitRepo
			if mpr.HeadRepoID != ctx.Repo.Repository.ID {
				if headRepo, err = gitrepo.OpenRepository(workCtx, mpr.HeadRepo); err != nil {
					ctx.ServerError("OpenRepository", err)
					return
				}
				defer headRepo.Close()
			}
			if err := repo_service.DeleteBranchAfterMerge(workCtx, ctx.Doer, mpr, headRepo); err != nil {
				message, ok := branchKeptMessage(ctx, err)
				if !ok {
					log.Error("DeleteBranchAfterMerge %-v: %v", mpr, err)
					message = ctx.Tr("repo.branch.deletion_failed", mpr.HeadBranch)
				}
				kept = append(kept, string(ctx.Tr("repo.pulls.stack.branch_kept", index, message)))
			}
		}
		if len(kept) > 0 {
			flash := ctx.Flash.Error
			if !form.DeleteBranchAfterMerge {
				flash = ctx.Flash.Info // deletion was forced by the setting: a kept branch is not an error
			}
			flash(template.HTML(strings.Join(kept, "<br>")))
		}
	}

	total := len(heads)
	if mergeErr == nil {
		ctx.Flash.Success(ctx.Locale.TrPluralString(len(merged), "repo.pulls.stack.merged", len(merged), base))
		ctx.Redirect(issue.Link())
		return
	}

	var stopped pull_service.ErrStackMerge
	cause := mergeErr
	if errors.As(mergeErr, &stopped) {
		cause = stopped.Err
	}
	reason, alone, ok := stackCause(ctx, issue, stopped.Index, len(merged), cause)
	if !ok {
		if len(merged) == 0 {
			ctx.ServerError("MergeStack", mergeErr)
			return
		}
		// some are merged already: say so and what is left
		log.Error("MergeStack %-v: %v", pr, mergeErr)
		reason, alone = ctx.Tr("repo.pulls.stack.unexpected"), false
	}
	switch {
	case len(merged) > 0:
		partial := ctx.Locale.TrPluralString(total, "repo.pulls.stack.merged_partial", len(merged), total, stackLink(ctx, stopped.Index), reason)
		ctx.Flash.Error(templates.HTMLFormat("%s<br> %s", partial, stackWhatNow(ctx, pr.Index, base, heads, len(merged))))
	case alone:
		ctx.Flash.Error(ctx.Tr("repo.pulls.stack.nothing_merged", reason))
	default:
		ctx.Flash.Error(ctx.Tr("repo.pulls.stack.nothing_merged", ctx.Tr("repo.pulls.stack.cant_merge", stackLink(ctx, stopped.Index), reason)))
	}
	ctx.Redirect(issue.Link())
}

// queueStack adds the pull requests of the stack of a pull request, from the bottom up to it, to the merge queue that
// the base branch of the stack requires.
func queueStack(ctx *context.Context, form *forms.MergeStackForm, issue *issues_model.Issue, heads []pull_service.StackHead) {
	err := mergequeue.AddStack(ctx, ctx.Doer, &ctx.Repo.Permission, issue.PullRequest, repo_model.MergeStyle(form.Do), form.DeleteBranchAfterMerge, heads)
	if err == nil {
		ctx.Flash.Success(ctx.Locale.TrPluralString(len(heads), "repo.pulls.stack.queued", len(heads)))
		ctx.Redirect(issue.Link())
		return
	}
	var stopped pull_service.ErrStackMerge
	cause := err
	if errors.As(err, &stopped) {
		cause = stopped.Err
	}
	reason, alone, ok := stackCause(ctx, issue, stopped.Index, 0, cause)
	if msg, refused := ctx.PersonalRepoRefusal(err); refused {
		reason, alone, ok = msg, true, true
	}
	switch {
	case errors.Is(err, util.ErrPermissionDenied):
		ctx.Flash.Error(ctx.Tr("repo.pulls.stack.nothing_queued", ctx.Tr("repo.pulls.no_merge_access")))
	case !ok:
		ctx.ServerError("AddStack", err)
		return
	case alone:
		ctx.Flash.Error(ctx.Tr("repo.pulls.stack.nothing_queued", reason))
	default:
		ctx.Flash.Error(ctx.Tr("repo.pulls.stack.nothing_queued", ctx.Tr("repo.pulls.stack.cant_merge", stackLink(ctx, stopped.Index), reason)))
	}
	ctx.Redirect(issue.Link())
}

// stackWhatNow says which pull requests of a stack that stopped are merged, which are still open, where they point
// now and what to do next. The first merged of heads are merged, base is where they went and top the pull request the
// merge was started from.
func stackWhatNow(ctx *context.Context, top int64, base string, heads []pull_service.StackHead, merged int) template.HTML {
	links := func(heads []pull_service.StackHead) template.HTML {
		indexes := make([]int64, len(heads))
		for i, h := range heads {
			indexes[i] = h.Index
		}
		return stackLinks(ctx, indexes)
	}
	done, open := heads[:merged], heads[merged:]
	next := stackLink(ctx, open[0].Index)
	var parts []template.HTML
	if len(done) == 1 {
		parts = append(parts, ctx.Tr("repo.pulls.stack.now_merged_one", links(done), base))
	} else {
		parts = append(parts, ctx.Tr("repo.pulls.stack.now_merged_many", links(done), base))
	}
	if len(open) == 1 {
		parts = append(parts, ctx.Tr("repo.pulls.stack.now_open_one", links(open), base))
	} else {
		parts = append(parts, ctx.Tr("repo.pulls.stack.now_open_many", links(open), next, base))
	}
	if open[len(open)-1].Index == top && len(open) == 1 {
		parts = append(parts, ctx.Tr("repo.pulls.stack.fix_again", next))
	} else {
		parts = append(parts, ctx.Tr("repo.pulls.stack.fix_from", next, stackLink(ctx, top)))
	}
	return templates.HTMLFormat("%s %s %s", parts[0], parts[1], parts[2])
}

// parseStackHeads parses the "<index>:<head commit>" values of a stack form.
func parseStackHeads(values []string) []pull_service.StackHead {
	heads := make([]pull_service.StackHead, len(values))
	for i, h := range values {
		index, sha, _ := strings.Cut(h, ":")
		heads[i].Index, _ = strconv.ParseInt(index, 10, 64) // 0 never matches a pull request
		heads[i].HeadCommitID = sha
	}
	return heads
}

// RestackStack restacks the pull requests of the stack of a pull request, from the bottom up to it.
func RestackStack(ctx *context.Context) {
	form := web.GetForm(ctx).(*forms.RestackStackForm)
	issue, ok := getPullInfo(ctx)
	if !ok {
		return
	}
	pr := issue.PullRequest
	pr.Issue = issue
	pr.Issue.Repo = ctx.Repo.Repository

	restacked, err := pull_service.RestackStack(ctx, ctx.Doer, pr, parseStackHeads(form.Heads))
	var done template.HTML
	if len(restacked) > 0 {
		done = ctx.Locale.TrPluralString(len(restacked), "repo.pulls.stack.restacked", stackLinks(ctx, restacked))
	}
	switch {
	case err == nil && len(restacked) == 0:
		ctx.Flash.Info(ctx.Tr("repo.pulls.stack.restack_nothing"))
	case err == nil:
		ctx.Flash.Success(done)
	default:
		var stopped pull_service.ErrStackMerge
		cause := err
		if errors.As(err, &stopped) {
			cause = stopped.Err
		}
		reason, alone, ok := stackCause(ctx, issue, stopped.Index, len(restacked), cause)
		if !ok {
			if len(restacked) == 0 {
				ctx.ServerError("RestackStack", err)
				return
			}
			log.Error("RestackStack %-v: %v", pr, err)
			reason = ctx.Tr("repo.pulls.stack.unexpected")
		}
		message := ctx.Tr("repo.pulls.stack.restack_failed", reason)
		if !alone {
			message = ctx.Tr("repo.pulls.stack.restack_stopped", stackLink(ctx, stopped.Index), reason)
		}
		if done != "" {
			message = templates.HTMLFormat("%s<br> %s", done, message)
		}
		ctx.Flash.Error(message)
	}
	ctx.Redirect(issue.Link())
}
