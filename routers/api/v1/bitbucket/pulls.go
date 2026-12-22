// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/routers/api/v1/repo"
	"forgejo.org/services/context"
	issue_service "forgejo.org/services/issue"
	pull_service "forgejo.org/services/pull"

	"xorm.io/builder"
)

const (
	exNoSuchPullRequest = "com.atlassian.bitbucket.pull.NoSuchPullRequestException"
	exPullOutOfDate     = "com.atlassian.bitbucket.pull.PullRequestOutOfDateException"
	exIllegalPullState  = "com.atlassian.bitbucket.pull.IllegalPullRequestStateException"
	exInvalidReviewer   = "com.atlassian.bitbucket.pull.InvalidPullRequestReviewersException"

	// maxPullLimit caps a page of pull requests: each one reads two refs and its reviewers.
	maxPullLimit = 100
)

// PullRequestRef is Bitbucket's RestPullRequestRef.
type PullRequestRef struct {
	ID           string      `json:"id"`
	DisplayID    string      `json:"displayId"`
	LatestCommit string      `json:"latestCommit"`
	Type         string      `json:"type"`
	Repository   *Repository `json:"repository"`
}

// Participant is Bitbucket's RestPullRequestParticipant.
type Participant struct {
	User               *User  `json:"user"`
	LastReviewedCommit string `json:"lastReviewedCommit,omitempty"`
	Role               string `json:"role"`
	Approved           bool   `json:"approved"`
	Status             string `json:"status"`
}

// MergeResult is the mergeResult property of a pull request.
type MergeResult struct {
	Outcome string `json:"outcome"`
	Current bool   `json:"current"`
}

// PullRequestProperties are the properties of a pull request.
type PullRequestProperties struct {
	MergeResult       *MergeResult `json:"mergeResult,omitempty"`
	ResolvedTaskCount int64        `json:"resolvedTaskCount"`
	CommentCount      int          `json:"commentCount"`
	OpenTaskCount     int64        `json:"openTaskCount"`
}

// PullRequest is Bitbucket's RestPullRequest; times are in milliseconds.
type PullRequest struct {
	ID           int64                 `json:"id"`
	Version      int64                 `json:"version"`
	Title        string                `json:"title"`
	Description  string                `json:"description,omitempty"`
	State        string                `json:"state"`
	Open         bool                  `json:"open"`
	Closed       bool                  `json:"closed"`
	Draft        bool                  `json:"draft"`
	CreatedDate  int64                 `json:"createdDate"`
	UpdatedDate  int64                 `json:"updatedDate"`
	ClosedDate   int64                 `json:"closedDate,omitempty"`
	FromRef      *PullRequestRef       `json:"fromRef"`
	ToRef        *PullRequestRef       `json:"toRef"`
	Locked       bool                  `json:"locked"`
	Author       *Participant          `json:"author"`
	Reviewers    []*Participant        `json:"reviewers"`
	Participants []*Participant        `json:"participants"`
	Properties   PullRequestProperties `json:"properties"`
	Links        map[string][]Link     `json:"links"`
}

// pullState is Bitbucket's state of a pull request.
func pullState(pr *issues_model.PullRequest) string {
	switch {
	case pr.HasMerged:
		return "MERGED"
	case pr.Issue.IsClosed:
		return "DECLINED"
	}
	return "OPEN"
}

// mergeOutcome is Bitbucket's outcome of the conflict check of an open pull request.
func mergeOutcome(pr *issues_model.PullRequest) string {
	switch pr.Status {
	case issues_model.PullRequestStatusConflict:
		return "CONFLICTED"
	case issues_model.PullRequestStatusMergeable, issues_model.PullRequestStatusEmpty, issues_model.PullRequestStatusAncestor:
		return "CLEAN"
	}
	return "UNKNOWN"
}

// reviewStatus is the Bitbucket status of a reviewer's latest review.
func reviewStatus(t issues_model.ReviewType) string {
	switch t {
	case issues_model.ReviewTypeApprove:
		return "APPROVED"
	case issues_model.ReviewTypeReject:
		return "NEEDS_WORK"
	}
	return "UNAPPROVED"
}

// pullLoader answers pull requests of the request's repository, loading what they show with one query per kind for
// the whole list.
type pullLoader struct {
	ctx      *context.APIContext
	repos    map[int64]*Repository
	reviews  map[int64][]*issues_model.Review // latest review (or request) of each reviewer, by issue
	comments map[int64][]int64                // posters of comments, by issue
	tasks    map[int64][2]int64               // open and done tasks, by issue
	users    map[int64]*user_model.User
}

func (l *pullLoader) load(prs issues_model.PullRequestList) error {
	ctx := l.ctx
	if _, err := prs.LoadIssues(ctx); err != nil {
		return err
	}
	if err := prs.LoadHeadRepos(ctx); err != nil {
		return err
	}
	ids := prs.GetIssueIDs()
	l.reviews = map[int64][]*issues_model.Review{}
	l.comments = map[int64][]int64{}
	l.tasks = map[int64][2]int64{}
	l.repos = map[int64]*Repository{}
	if len(ids) == 0 {
		return nil
	}

	var reviews []*issues_model.Review
	latest := builder.Select("max(id)").From("review").Where(builder.In("issue_id", ids).And(builder.Eq{
		"reviewer_team_id": 0, "dismissed": false, "original_author_id": 0,
	}).And(builder.In("type", issues_model.ReviewTypeApprove, issues_model.ReviewTypeReject, issues_model.ReviewTypeRequest))).
		GroupBy("issue_id, reviewer_id")
	if err := db.GetEngine(ctx).In("id", latest).Asc("id").Find(&reviews); err != nil {
		return err
	}
	userIDs := make([]int64, 0, len(prs)+len(reviews))
	for _, r := range reviews {
		l.reviews[r.IssueID] = append(l.reviews[r.IssueID], r)
		userIDs = append(userIDs, r.ReviewerID)
	}

	var posters []struct {
		IssueID  int64
		PosterID int64
	}
	if err := db.GetEngine(ctx).Table("comment").Select("DISTINCT `comment`.issue_id, `comment`.poster_id").
		Join("LEFT", "`review`", "`review`.id = `comment`.review_id").
		Where(builder.In("`comment`.issue_id", ids)).
		And(builder.In("`comment`.type", issues_model.CommentTypeComment, issues_model.CommentTypeCode, issues_model.CommentTypeReview)).
		And(builder.IsNull{"`review`.type"}.Or(builder.Neq{"`review`.type": issues_model.ReviewTypePending})).
		OrderBy("`comment`.poster_id").Find(&posters); err != nil {
		return err
	}
	for _, p := range posters {
		l.comments[p.IssueID] = append(l.comments[p.IssueID], p.PosterID)
		userIDs = append(userIDs, p.PosterID)
	}

	var counts []struct {
		IssueID int64
		IsDone  bool
		N       int64
	}
	if err := db.GetEngine(ctx).Table("pull_task").Select("issue_id, is_done, count(*) AS n").
		Where(builder.In("issue_id", ids)).GroupBy("issue_id, is_done").Find(&counts); err != nil {
		return err
	}
	for _, c := range counts {
		t := l.tasks[c.IssueID]
		if c.IsDone {
			t[1] = c.N
		} else {
			t[0] = c.N
		}
		l.tasks[c.IssueID] = t
	}

	for _, pr := range prs {
		userIDs = append(userIDs, pr.Issue.PosterID)
	}
	var err error
	l.users, err = user_model.GetUsersByIDsWithBots(ctx, userIDs)
	return err
}

func (l *pullLoader) user(id int64) *User {
	_, u := user_model.GetUserFromMap(id, l.users)
	return toUser(l.ctx, u)
}

// repository answers a repository a pull request names, with its project.
func (l *pullLoader) repository(r *repo_model.Repository) (*Repository, error) {
	if out, ok := l.repos[r.ID]; ok {
		return out, nil
	}
	if err := r.LoadOwner(l.ctx); err != nil {
		return nil, err
	}
	var project *Project
	if r.GroupID != 0 {
		group, err := repo_model.GetRepoGroupByID(l.ctx, r.OwnerID, r.GroupID)
		if err != nil {
			return nil, err
		}
		keys, err := repo_model.BitbucketProjectKeys(l.ctx, []int64{group.ID})
		if err != nil {
			return nil, err
		}
		project = toProject(projectKey(keys, r.Owner.Name, group), r.Owner.Name, group)
	}
	out := toRepository(r, r.Owner, project)
	l.repos[r.ID] = out
	return out, nil
}

// refCommit reads a ref of the request's repository, "" if it is gone.
func refCommit(ctx *context.APIContext, ref string) string {
	id, err := ctx.Repo().GitRepo.GetRefCommitID(ref)
	if err != nil && !git.IsErrNotExist(err) {
		log.Error("GetRefCommitID(%s): %v", ref, err)
	}
	return id
}

func (l *pullLoader) toPullRequest(pr *issues_model.PullRequest) (*PullRequest, error) {
	ctx := l.ctx
	issue := pr.Issue
	pr.BaseRepo = ctx.Repo().Repository
	issue.Repo = pr.BaseRepo
	toRepo, err := l.repository(pr.BaseRepo)
	if err != nil {
		return nil, err
	}
	fromRepo := toRepo
	if pr.HeadRepo != nil && pr.HeadRepoID != pr.BaseRepoID {
		if fromRepo, err = l.repository(pr.HeadRepo); err != nil {
			return nil, err
		}
	}
	out := &PullRequest{
		ID:          pr.Index,
		Version:     pr.Version,
		Title:       issue.Title,
		Description: issue.Content,
		State:       pullState(pr),
		Open:        !issue.IsClosed,
		Closed:      issue.IsClosed,
		Draft:       issues_model.HasWorkInProgressPrefix(issue.Title),
		CreatedDate: int64(issue.CreatedUnix) * 1000,
		UpdatedDate: int64(issue.UpdatedUnix) * 1000,
		FromRef: &PullRequestRef{
			ID: git.BranchPrefix + pr.HeadBranch, DisplayID: pr.HeadBranch, Type: "BRANCH", Repository: fromRepo,
			LatestCommit: refCommit(ctx, pr.GetGitRefName()),
		},
		ToRef: &PullRequestRef{
			ID: git.BranchPrefix + pr.BaseBranch, DisplayID: pr.BaseBranch, Type: "BRANCH", Repository: toRepo,
			LatestCommit: refCommit(ctx, git.BranchPrefix+pr.BaseBranch),
		},
		Locked:       issue.IsLocked,
		Author:       &Participant{User: l.user(issue.PosterID), Role: "AUTHOR", Status: "UNAPPROVED"},
		Reviewers:    []*Participant{},
		Participants: []*Participant{},
		Properties: PullRequestProperties{
			CommentCount:      issue.NumComments,
			OpenTaskCount:     l.tasks[issue.ID][0],
			ResolvedTaskCount: l.tasks[issue.ID][1],
		},
		Links: map[string][]Link{"self": {{Href: issue.HTMLURL()}}},
	}
	if issue.IsClosed {
		out.ClosedDate = int64(issue.ClosedUnix) * 1000
		if pr.HasMerged {
			out.ClosedDate = int64(pr.MergedUnix) * 1000
		}
	} else {
		out.Properties.MergeResult = &MergeResult{Outcome: mergeOutcome(pr), Current: true}
	}
	seen := []int64{issue.PosterID}
	for _, r := range l.reviews[issue.ID] {
		if slices.Contains(seen, r.ReviewerID) {
			continue
		}
		seen = append(seen, r.ReviewerID)
		p := &Participant{User: l.user(r.ReviewerID), Role: "REVIEWER", Status: reviewStatus(r.Type), Approved: r.Type == issues_model.ReviewTypeApprove}
		if r.Type != issues_model.ReviewTypeRequest {
			p.LastReviewedCommit = r.CommitID
		}
		out.Reviewers = append(out.Reviewers, p)
	}
	for _, id := range l.comments[issue.ID] {
		if !slices.Contains(seen, id) {
			seen = append(seen, id)
			out.Participants = append(out.Participants, &Participant{User: l.user(id), Role: "PARTICIPANT", Status: "UNAPPROVED"})
		}
	}
	return out, nil
}

// toPullRequests answers pull requests of the request's repository.
func toPullRequests(ctx *context.APIContext, prs issues_model.PullRequestList) ([]*PullRequest, error) {
	l := &pullLoader{ctx: ctx}
	if err := l.load(prs); err != nil {
		return nil, err
	}
	out := make([]*PullRequest, 0, len(prs))
	for _, pr := range prs {
		v, err := l.toPullRequest(pr)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// answerPull answers the pull request of the request (reloaded, so it shows what a write changed) with status.
func answerPull(ctx *context.APIContext, status int) {
	pr, err := issues_model.GetPullRequestByIndex(ctx, ctx.Repo().Repository.ID, getState(ctx.Req.Context()).pull.Index)
	if err != nil {
		serverError(ctx, "GetPullRequestByIndex", err)
		return
	}
	out, err := toPullRequests(ctx, issues_model.PullRequestList{pr})
	if err != nil {
		serverError(ctx, "toPullRequests", err)
		return
	}
	ctx.JSON(status, out[0])
}

// writeError answers status with Bitbucket's error of exceptionName, kept as written by ErrorShape.
func writeError(ctx *context.APIContext, status int, exceptionName, message string) {
	getState(ctx.Req.Context()).shaped = true
	ctx.JSON(status, newErrors(exceptionName, message))
}

// PullRequestAssignment loads the pull request `{pullRequestId}` of the request's repository.
func PullRequestAssignment(ctx *context.APIContext) {
	id := ctx.Params("pullRequestId")
	repo := ctx.Repo().Repository
	index, err := strconv.ParseInt(id, 10, 64)
	var pr *issues_model.PullRequest
	if err == nil {
		pr, err = issues_model.GetPullRequestByIndex(ctx, repo.ID, index)
	}
	if err == nil {
		err = pr.LoadIssue(ctx)
	}
	if err != nil && (issues_model.IsErrPullRequestNotExist(err) || errors.Is(err, strconv.ErrSyntax) || errors.Is(err, strconv.ErrRange)) {
		writeNotFound(ctx, exNoSuchPullRequest, fmt.Sprintf("No pull request exists with ID %s for this repository %s.", id, repo.LowerName))
		return
	} else if err != nil {
		serverError(ctx, "GetPullRequestByIndex", err)
		return
	}
	pr.Issue.Repo = repo
	pr.BaseRepo = repo
	getState(ctx.Req.Context()).pull = pr
}

// Pull is the pull request of the request, nil before PullRequestAssignment.
func Pull(ctx *context.APIContext) *issues_model.PullRequest {
	return getState(ctx.Req.Context()).pull
}

// ListPullRequests lists the pull requests into the repository, newest first: `state` OPEN (default), DECLINED,
// MERGED or ALL; `at` a branch, the target branch with `direction` INCOMING (default) or the source branch with
// OUTGOING; `order` NEWEST (default) or OLDEST.
func ListPullRequests(ctx *context.APIContext) {
	repo := ctx.Repo().Repository
	cond := builder.NewCond().And(builder.Eq{"pull_request.base_repo_id": repo.ID})
	switch strings.ToUpper(ctx.FormString("state")) {
	case "", "OPEN":
		cond = cond.And(builder.Eq{"issue.is_closed": false})
	case "DECLINED":
		cond = cond.And(builder.Eq{"issue.is_closed": true, "pull_request.has_merged": false})
	case "MERGED":
		cond = cond.And(builder.Eq{"pull_request.has_merged": true})
	case "ALL":
	default:
		ctx.Error(http.StatusBadRequest, "", "state must be OPEN, DECLINED, MERGED or ALL.")
		return
	}
	column := "pull_request.base_branch"
	switch strings.ToUpper(ctx.FormString("direction")) {
	case "", "INCOMING":
	case "OUTGOING":
		// from this repository: the pull requests into it (a fork's pull requests are listed by their target)
		column = "pull_request.head_branch"
		cond = cond.And(builder.Eq{"pull_request.head_repo_id": repo.ID})
	default:
		ctx.Error(http.StatusBadRequest, "", "direction must be INCOMING or OUTGOING.")
		return
	}
	if at := ctx.FormString("at"); at != "" {
		cond = cond.And(builder.Eq{column: strings.TrimPrefix(at, git.BranchPrefix)})
	}
	order := "pull_request.`index` DESC"
	switch strings.ToUpper(ctx.FormString("order")) {
	case "", "NEWEST":
	case "OLDEST":
		order = "pull_request.`index` ASC"
	default:
		ctx.Error(http.StatusBadRequest, "", "order must be NEWEST or OLDEST.")
		return
	}
	start, limit := pageParamsWith(ctx, defaultLimit, maxPullLimit)
	prs := make(issues_model.PullRequestList, 0, limit+1)
	if err := db.GetEngine(ctx).Join("INNER", "issue", "issue.id = pull_request.issue_id").Where(cond).
		OrderBy(order).Limit(limit+1, start).Find(&prs); err != nil {
		serverError(ctx, "ListPullRequests", err)
		return
	}
	values, err := toPullRequests(ctx, prs)
	if err != nil {
		serverError(ctx, "toPullRequests", err)
		return
	}
	ctx.JSON(http.StatusOK, newPage(values, start, limit))
}

// GetPullRequest answers one pull request.
func GetPullRequest(ctx *context.APIContext) {
	answerPull(ctx, http.StatusOK)
}

// pullRef is a ref of a pull request request: a branch, and the repository it is in.
type pullRef struct {
	ID         string `json:"id"`
	Repository *struct {
		Slug    string `json:"slug"`
		Project *struct {
			Key string `json:"key"`
		} `json:"project"`
	} `json:"repository"`
}

// branch is the branch the ref names; on false it has answered 400.
func (r *pullRef) branch(ctx *context.APIContext, field string) (string, bool) {
	name := strings.TrimPrefix(r.ID, git.BranchPrefix)
	if name == "" || strings.HasPrefix(r.ID, "refs/") && !strings.HasPrefix(r.ID, git.BranchPrefix) || hasControl(name) {
		ctx.Error(http.StatusBadRequest, "", field+".id must name a branch.")
		return "", false
	}
	return name, true
}

// inRepo reports whether the ref is in the request's repository (or names no repository).
func (r *pullRef) inRepo(ctx *context.APIContext) bool {
	if r.Repository == nil {
		return true
	}
	key := ""
	if r.Repository.Project != nil {
		key = r.Repository.Project.Key
	}
	repo, _, err := findRepository(ctx, key, r.Repository.Slug)
	return err == nil && repo.ID == ctx.Repo().Repository.ID
}

// participantRequest is Bitbucket's RestPullRequestParticipant in a request.
type participantRequest struct {
	User   userRef `json:"user"`
	Role   string  `json:"role"`
	Status string  `json:"status"`
}

// pullRequestRequest is Bitbucket's RestPullRequest in a create or update request.
type pullRequestRequest struct {
	Title       *string               `json:"title"`
	Description *string               `json:"description"`
	FromRef     *pullRef              `json:"fromRef"`
	ToRef       *pullRef              `json:"toRef"`
	Reviewers   *[]participantRequest `json:"reviewers"`
	Draft       *bool                 `json:"draft"`
	Version     *int64                `json:"version"`
}

// withDraft adds the first work-in-progress prefix to title, or removes the one it has.
func withDraft(title string, draft bool) string {
	prefixes := setting.Repository.PullRequest.WorkInProgressPrefixes
	if issues_model.HasWorkInProgressPrefix(title) == draft || draft && len(prefixes) == 0 {
		return title
	}
	if draft {
		return prefixes[0] + " " + title
	}
	for _, p := range prefixes {
		if strings.HasPrefix(strings.ToUpper(title), strings.ToUpper(p)) {
			return strings.TrimSpace(title[len(p):])
		}
	}
	return title
}

// reviewerUsersOf loads the users of a reviewer list (the doer can see them, or they answer as missing); on false it
// has answered 400.
func reviewerUsersOf(ctx *context.APIContext, reviewers []participantRequest) ([]*user_model.User, bool) {
	users := make([]*user_model.User, 0, len(reviewers))
	for _, r := range reviewers {
		u, ok := participantUser(ctx, r.User)
		if !ok {
			return nil, false
		}
		if !slices.ContainsFunc(users, func(o *user_model.User) bool { return o.ID == u.ID }) {
			users = append(users, u)
		}
	}
	return users, true
}

// participantUser loads a user a request names; on false it has answered 400.
func participantUser(ctx *context.APIContext, ref userRef) (*user_model.User, bool) {
	label := cmpString(ref.Name, ref.Slug)
	var u *user_model.User
	var err error
	if ref.ID != 0 {
		label = strconv.FormatInt(ref.ID, 10)
		u, err = user_model.GetUserByID(ctx, ref.ID)
	} else if label != "" {
		u, err = user_model.GetUserByName(ctx, label)
	}
	if err != nil && !user_model.IsErrUserNotExist(err) {
		serverError(ctx, "GetUser", err)
		return nil, false
	}
	if !usableUser(ctx, u) {
		writeError(ctx, http.StatusBadRequest, exInvalidReviewer, fmt.Sprintf("No such user '%s'.", label))
		return nil, false
	}
	return u, true
}

// checkReviewers checks that the doer may add (or remove) the review requests of users on issue, as the native API
// does; on false it has answered.
func checkReviewers(ctx *context.APIContext, issue *issues_model.Issue, users []*user_model.User, isAdd bool) bool {
	if len(users) == 0 {
		return true
	}
	if !repo.ReviewRequestsAllowed(ctx) {
		return false
	}
	for _, u := range users {
		err := issue_service.IsValidReviewRequest(ctx, u, ctx.Doer(), isAdd, issue)
		if issues_model.IsErrNotValidReviewRequest(err) {
			writeError(ctx, http.StatusBadRequest, exInvalidReviewer, fmt.Sprintf("'%s' can't be a reviewer of this pull request: %s.", u.Name, err.(issues_model.ErrNotValidReviewRequest).Reason))
			return false
		} else if err != nil {
			serverError(ctx, "IsValidReviewRequest", err)
			return false
		}
	}
	return true
}

// CreatePullRequest creates a pull request into the repository, through the native create (the target branch's
// rules, title rules and quotas apply), and requests reviews of `reviewers`; 201.
func CreatePullRequest(ctx *context.APIContext) {
	var req pullRequestRequest
	if !readJSON(ctx, &req) {
		return
	}
	base := ctx.Repo().Repository
	if req.Title == nil || strings.TrimSpace(*req.Title) == "" || req.FromRef == nil {
		ctx.Error(http.StatusBadRequest, "", "A pull request needs a title and a fromRef.")
		return
	}
	head, ok := req.FromRef.branch(ctx, "fromRef")
	if !ok {
		return
	}
	var target string
	if req.ToRef != nil {
		if target, ok = req.ToRef.branch(ctx, "toRef"); !ok {
			return
		}
	}
	if !req.FromRef.inRepo(ctx) || req.ToRef != nil && !req.ToRef.inRepo(ctx) {
		ctx.Error(http.StatusBadRequest, "", "fromRef and toRef must be branches of this repository: pull requests from another repository are not supported here.")
		return
	}
	var reviewers []*user_model.User
	if req.Reviewers != nil {
		if reviewers, ok = reviewerUsersOf(ctx, *req.Reviewers); !ok {
			return
		}
		// checked as for the pull request it will be, before anything is created
		if !checkReviewers(ctx, &issues_model.Issue{Repo: base, RepoID: base.ID, PosterID: ctx.Doer().ID, IsPull: true}, reviewers, true) {
			return
		}
	}
	title := *req.Title
	if req.Draft != nil {
		title = withDraft(title, *req.Draft)
	}
	form := api.CreatePullRequestOption{Head: head, Base: target, Title: title}
	if req.Description != nil {
		form.Body = *req.Description
	}
	pr, ok := repo.CreatePull(ctx, form)
	if !ok {
		return
	}
	getState(ctx.Req.Context()).pull = pr
	if len(reviewers) > 0 {
		if err := pr.LoadIssue(ctx); err != nil {
			serverError(ctx, "LoadIssue", err)
			return
		}
		pr.Issue.Repo = base
		if _, ok := repo.ApplyReviewRequests(ctx, pr, reviewers, true); !ok {
			return
		}
	}
	answerPull(ctx, http.StatusCreated)
}

// mayEditPull is the native edit's rule, checked before a version is claimed: the author or a writer of pull
// requests; on false it has answered 403.
func mayEditPull(ctx *context.APIContext) bool {
	if Pull(ctx).Issue.IsPoster(ctx.Doer().ID) || ctx.Repo().CanWrite(unit.TypePullRequests) {
		return true
	}
	writeError(ctx, http.StatusForbidden, exCommentPermission, "You are not permitted to change this pull request.")
	return false
}

// claimVersion claims the version a request names and answers Bitbucket's 409 when the pull request changed since;
// ok is false when it answered. The caller defers release, which undoes the claim when the request is refused.
func claimVersion(ctx *context.APIContext, version *int64) (release func(), ok bool) {
	pr := getState(ctx.Req.Context()).pull
	if version == nil {
		return func() {}, true
	}
	current := pr.Version
	if err := issues_model.ClaimPullRequestVersion(ctx, pr, *version); errors.Is(err, issues_model.ErrPullRequestVersionConflict) {
		getState(ctx.Req.Context()).shaped = true
		e := outOfDate{ErrorMessage: ErrorMessage{
			Message:       "You are attempting to modify a pull request based on out-of-date information.",
			ExceptionName: exPullOutOfDate,
		}, CurrentVersion: current, ExpectedVersion: *version}
		ctx.JSON(http.StatusConflict, map[string][]outOfDate{"errors": {e}})
		return nil, false
	} else if err != nil {
		serverError(ctx, "ClaimPullRequestVersion", err)
		return nil, false
	}
	return func() {
		if ctx.Resp.WrittenStatus() >= http.StatusBadRequest {
			if err := issues_model.ReleasePullRequestVersion(ctx, pr, *version); err != nil {
				log.Error("ReleasePullRequestVersion: %v", err)
			}
		}
	}, true
}

// outOfDate is Bitbucket's PullRequestOutOfDateException.
type outOfDate struct {
	ErrorMessage
	CurrentVersion  int64 `json:"currentVersion"`
	ExpectedVersion int64 `json:"expectedVersion"`
}

// queryVersion is the version of a request that names it as the `version` parameter or in its body.
func queryVersion(ctx *context.APIContext) (*int64, bool) {
	var body struct {
		Version *int64 `json:"version"`
	}
	if !readOptionalJSON(ctx, &body) {
		return nil, false
	}
	return formVersion(ctx, body.Version)
}

// formVersion is the `version` parameter of the request, else fallback.
func formVersion(ctx *context.APIContext, fallback *int64) (*int64, bool) {
	if v := ctx.FormString("version"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			ctx.Error(http.StatusBadRequest, "", "version must be a number.")
			return nil, false
		}
		return &n, true
	}
	return fallback, true
}

// UpdatePullRequest changes the title, description, target branch, draft state and reviewers (the list replaces the
// reviewers) of a pull request, through the native edit; `version` is required.
func UpdatePullRequest(ctx *context.APIContext) {
	var req pullRequestRequest
	if !readJSON(ctx, &req) {
		return
	}
	if req.Version == nil {
		ctx.Error(http.StatusBadRequest, "", "version is required.")
		return
	}
	pr := getState(ctx.Req.Context()).pull
	form := &api.EditPullRequestOption{Body: req.Description}
	if req.Title != nil {
		if strings.TrimSpace(*req.Title) == "" {
			ctx.Error(http.StatusBadRequest, "", "title may not be empty.")
			return
		}
		form.Title = *req.Title
	}
	if req.Draft != nil {
		form.Title = withDraft(cmpString(form.Title, pr.Issue.Title), *req.Draft)
	}
	if form.Title == pr.Issue.Title {
		form.Title = "" // unchanged: no title change in the timeline
	}
	if req.ToRef != nil {
		var ok bool
		if form.Base, ok = req.ToRef.branch(ctx, "toRef"); !ok {
			return
		}
	}
	var add, remove []*user_model.User
	if req.Reviewers != nil {
		users, ok := reviewerUsersOf(ctx, *req.Reviewers)
		if !ok {
			return
		}
		if add, remove, ok = reviewerChanges(ctx, pr, users); !ok {
			return
		}
		if !checkReviewers(ctx, pr.Issue, add, true) || !checkReviewers(ctx, pr.Issue, remove, false) {
			return
		}
	}
	if !mayEditPull(ctx) {
		return
	}
	release, ok := claimVersion(ctx, req.Version)
	if !ok {
		return
	}
	defer release()
	if !repo.ApplyPullEdit(ctx, pr, form) {
		return
	}
	for _, change := range []struct {
		users []*user_model.User
		add   bool
	}{{add, true}, {remove, false}} {
		if len(change.users) > 0 {
			if _, ok := repo.ApplyReviewRequests(ctx, pr, change.users, change.add); !ok {
				return
			}
		}
	}
	answerPull(ctx, http.StatusOK)
}

// reviewerChanges compares the reviewers of pr with users: who to ask for a review, and whose pending request to
// withdraw. A reviewer who already reviewed keeps the review.
func reviewerChanges(ctx *context.APIContext, pr *issues_model.PullRequest, users []*user_model.User) (add, remove []*user_model.User, ok bool) {
	reviews, err := issues_model.GetReviewsByIssueID(ctx, pr.IssueID)
	if err != nil {
		serverError(ctx, "GetReviewsByIssueID", err)
		return nil, nil, false
	}
	wanted := func(id int64) bool {
		return slices.ContainsFunc(users, func(u *user_model.User) bool { return u.ID == id })
	}
	for _, u := range users {
		if !slices.ContainsFunc(reviews, func(r *issues_model.Review) bool { return r.ReviewerTeamID == 0 && r.ReviewerID == u.ID }) {
			add = append(add, u)
		}
	}
	for _, r := range reviews {
		if r.ReviewerTeamID != 0 || r.Type != issues_model.ReviewTypeRequest || wanted(r.ReviewerID) {
			continue
		}
		if err := r.LoadReviewer(ctx); err != nil {
			serverError(ctx, "LoadReviewer", err)
			return nil, nil, false
		}
		remove = append(remove, r.Reviewer)
	}
	return add, remove, true
}

// setPullState declines (closes) or reopens the pull request through the native edit; `version` is checked when
// given.
func setPullState(ctx *context.APIContext, declined bool) {
	pr := getState(ctx.Req.Context()).pull
	version, ok := queryVersion(ctx)
	if !ok {
		return
	}
	switch {
	case pr.HasMerged:
		writeError(ctx, http.StatusConflict, exIllegalPullState, "The pull request is already merged.")
		return
	case pr.Issue.IsClosed == declined:
		writeError(ctx, http.StatusConflict, exIllegalPullState, map[bool]string{true: "The pull request is already declined.", false: "The pull request is already open."}[declined])
		return
	}
	if !mayEditPull(ctx) {
		return
	}
	release, ok := claimVersion(ctx, version)
	if !ok {
		return
	}
	defer release()
	state := string(api.StateOpen)
	if declined {
		state = string(api.StateClosed)
	}
	if repo.ApplyPullEdit(ctx, pr, &api.EditPullRequestOption{State: &state}) {
		answerPull(ctx, http.StatusOK)
	}
}

// DeclinePullRequest declines (closes) an open pull request.
func DeclinePullRequest(ctx *context.APIContext) { setPullState(ctx, true) }

// ReopenPullRequest reopens a declined pull request.
func ReopenPullRequest(ctx *context.APIContext) { setPullState(ctx, false) }

// ListParticipants lists the author, the reviewers and the other participants of a pull request.
func ListParticipants(ctx *context.APIContext) {
	pr := getState(ctx.Req.Context()).pull
	out, err := toPullRequests(ctx, issues_model.PullRequestList{pr})
	if err != nil {
		serverError(ctx, "toPullRequests", err)
		return
	}
	all := append(append([]*Participant{out[0].Author}, out[0].Reviewers...), out[0].Participants...)
	start, limit := pageParams(ctx)
	values := all[min(start, len(all)):]
	ctx.JSON(http.StatusOK, newPage(values[:min(len(values), limit+1)], start, limit))
}

// answerParticipant answers the participant u is on the pull request of the request.
func answerParticipant(ctx *context.APIContext, u *user_model.User) {
	pr := getState(ctx.Req.Context()).pull
	out, err := toPullRequests(ctx, issues_model.PullRequestList{pr})
	if err != nil {
		serverError(ctx, "toPullRequests", err)
		return
	}
	for _, p := range append(append([]*Participant{out[0].Author}, out[0].Reviewers...), out[0].Participants...) {
		if p.User.ID == u.ID {
			ctx.JSON(http.StatusOK, p)
			return
		}
	}
	ctx.JSON(http.StatusOK, &Participant{User: toUser(ctx, u), Role: "PARTICIPANT", Status: "UNAPPROVED"})
}

// changeReviewer asks u for a review, or withdraws the request, as the native review requests do.
func changeReviewer(ctx *context.APIContext, u *user_model.User, add bool) bool {
	pr := getState(ctx.Req.Context()).pull
	if !checkReviewers(ctx, pr.Issue, []*user_model.User{u}, add) {
		return false
	}
	_, ok := repo.ApplyReviewRequests(ctx, pr, []*user_model.User{u}, add)
	return ok
}

// AddParticipant makes a user a reviewer of the pull request (`role` REVIEWER, the only role Bitbucket assigns).
func AddParticipant(ctx *context.APIContext) {
	var req participantRequest
	if !readJSON(ctx, &req) {
		return
	}
	if req.Role != "REVIEWER" {
		ctx.Error(http.StatusBadRequest, "", "role must be REVIEWER.")
		return
	}
	u, ok := participantUser(ctx, req.User)
	if !ok {
		return
	}
	pr := getState(ctx.Req.Context()).pull
	reviews, err := issues_model.GetReviewsByIssueID(ctx, pr.IssueID)
	if err != nil {
		serverError(ctx, "GetReviewsByIssueID", err)
		return
	}
	// a reviewer already is one: asking again would withdraw their review's place
	if !slices.ContainsFunc(reviews, func(r *issues_model.Review) bool { return r.ReviewerTeamID == 0 && r.ReviewerID == u.ID }) &&
		!changeReviewer(ctx, u, true) {
		return
	}
	answerParticipant(ctx, u)
}

// slugUser loads the user `{userSlug}` names; on false it has answered 404.
func slugUser(ctx *context.APIContext) (*user_model.User, bool) {
	slug := ctx.Params("userSlug")
	u, err := user_model.GetUserByName(ctx, slug)
	if err != nil && !user_model.IsErrUserNotExist(err) {
		serverError(ctx, "GetUserByName", err)
		return nil, false
	}
	if !usableUser(ctx, u) {
		writeNotFound(ctx, exNoSuchUser, fmt.Sprintf("User %s does not exist.", slug))
		return nil, false
	}
	return u, true
}

// RemoveParticipant withdraws the pending review request of a reviewer; a review they submitted stays.
func RemoveParticipant(ctx *context.APIContext) {
	if u, ok := slugUser(ctx); ok && changeReviewer(ctx, u, false) {
		ctx.Status(http.StatusNoContent)
	}
}

// needsWorkText is the text of a review that marks a pull request as needing work: gitdepo's request for changes
// needs one, Bitbucket's status has none.
const needsWorkText = "Needs work"

// setReviewStatus submits the doer's review of the pull request: APPROVED approves, NEEDS_WORK requests changes,
// UNAPPROVED withdraws (dismisses) the doer's approval or request for changes.
func setReviewStatus(ctx *context.APIContext, status string) {
	pr := getState(ctx.Req.Context()).pull
	doer := ctx.Doer()
	var reviewType issues_model.ReviewType
	content := ""
	switch status {
	case "APPROVED":
		reviewType = issues_model.ReviewTypeApprove
	case "NEEDS_WORK":
		reviewType, content = issues_model.ReviewTypeReject, needsWorkText
	case "UNAPPROVED":
		reviewType = issues_model.ReviewTypeUnknown
	default:
		ctx.Error(http.StatusBadRequest, "", "status must be APPROVED, NEEDS_WORK or UNAPPROVED.")
		return
	}
	if pr.HasMerged || pr.Issue.IsClosed {
		writeError(ctx, http.StatusConflict, exIllegalPullState, "The pull request is not open.")
		return
	}
	if pr.Issue.IsPoster(doer.ID) {
		ctx.Error(http.StatusBadRequest, "", "The author of a pull request can't review it.")
		return
	}
	if reviewType == issues_model.ReviewTypeUnknown {
		review, err := issues_model.GetReviewByIssueIDUserIDAndTypes(ctx, pr.IssueID, doer.ID,
			[]issues_model.ReviewType{issues_model.ReviewTypeApprove, issues_model.ReviewTypeReject})
		if err == nil && !review.Dismissed {
			_, err = pull_service.DismissReview(ctx, review.ID, pr.BaseRepoID, "", doer, true, true)
		}
		if err != nil && !issues_model.IsErrReviewNotExist(err) {
			serverError(ctx, "DismissReview", err)
			return
		}
		answerParticipant(ctx, doer)
		return
	}
	// SubmitReview submits the doer's pending review: never publish their drafts from here
	if _, err := issues_model.GetCurrentReview(ctx, doer, pr.Issue); err == nil {
		writeError(ctx, http.StatusConflict, exIllegalPullState, "You have a pending review of this pull request: finish or discard it in gitdepo first.")
		return
	} else if !issues_model.IsErrReviewNotExist(err) {
		serverError(ctx, "GetCurrentReview", err)
		return
	}
	head, ok := pullHead(ctx, false)
	if !ok {
		return
	}
	_, _, err := pull_service.SubmitReview(ctx, doer, ctx.Repo().GitRepo, pr.Issue, reviewType, content, head, nil)
	if errors.Is(err, user_model.ErrBlockedByUser) {
		ctx.Error(http.StatusForbidden, "", "You can't review pull requests of this repository.")
		return
	} else if err != nil {
		serverError(ctx, "SubmitReview", err)
		return
	}
	answerParticipant(ctx, doer)
}

// SetParticipantStatus sets the doer's own review status (`{userSlug}` must be the doer).
func SetParticipantStatus(ctx *context.APIContext) {
	var req participantRequest
	if !readJSON(ctx, &req) {
		return
	}
	if !strings.EqualFold(ctx.Params("userSlug"), ctx.Doer().LowerName) {
		ctx.Error(http.StatusForbidden, "", "You can only change your own review status.")
		return
	}
	setReviewStatus(ctx, req.Status)
}

// Approve approves the pull request as the doer (the legacy approve endpoint).
func Approve(ctx *context.APIContext) { setReviewStatus(ctx, "APPROVED") }

// Unapprove withdraws the doer's approval (the legacy approve endpoint).
func Unapprove(ctx *context.APIContext) { setReviewStatus(ctx, "UNAPPROVED") }
