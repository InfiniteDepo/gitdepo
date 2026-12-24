// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pullexport

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/timeutil"

	"xorm.io/builder"
)

// skippedCommentTypes point at rows the document doesn't carry (other issues, commits outside the pull request,
// tracked times, projects) or are rebuilt from others, so Export leaves them out.
var skippedCommentTypes = []issues_model.CommentType{
	issues_model.CommentTypeIssueRef, issues_model.CommentTypeCommitRef, issues_model.CommentTypeCommentRef,
	issues_model.CommentTypePullRef, issues_model.CommentTypeStartTracking, issues_model.CommentTypeStopTracking,
	issues_model.CommentTypeAddTimeManual, issues_model.CommentTypeCancelTracking, issues_model.CommentTypeAddDependency,
	issues_model.CommentTypeRemoveDependency, issues_model.CommentTypeDeleteTimeManual, issues_model.CommentTypeProject,
	issues_model.CommentTypeProjectColumn, issues_model.CommentTypeChangeIssueRef, issues_model.CommentTypeAggregator,
	issues_model.CommentTypeRevertOpened, issues_model.CommentTypeReverted, issues_model.CommentTypePRMergeForwardStopped,
}

func timeOf(ts timeutil.TimeStamp) time.Time { return ts.AsTime().UTC() }

func optTime(ts timeutil.TimeStamp) *time.Time {
	if ts == 0 {
		return nil
	}
	t := timeOf(ts)
	return &t
}

// Export returns the pull requests of repo, and records the export in the audit log. It changes nothing else.
func Export(ctx context.Context, repo *repo_model.Repository) (*Document, error) {
	doc := &Document{
		Format: Format, Version: Version, Repository: repo.FullName(), RepositoryID: repo.ID,
		ObjectFormat: repo.ObjectFormatName, ExportedAt: time.Now().UTC(),
		Users: []*User{}, Labels: []*Label{}, Milestones: []*Milestone{}, PullRequests: []*PullRequest{},
	}
	e := db.GetEngine(ctx)
	pullIssues := builder.Select("id").From("issue").Where(builder.Eq{"repo_id": repo.ID, "is_pull": true})

	var issues []*issues_model.Issue
	if err := e.Where(builder.Eq{"repo_id": repo.ID, "is_pull": true}).Asc("`index`").Find(&issues); err != nil {
		return nil, err
	}
	var pulls []*issues_model.PullRequest
	if err := e.Where(builder.In("issue_id", pullIssues)).Find(&pulls); err != nil {
		return nil, err
	}
	pullByIssue := make(map[int64]*issues_model.PullRequest, len(pulls))
	for _, pr := range pulls {
		pullByIssue[pr.IssueID] = pr
	}
	var issueLabels []*issues_model.IssueLabel
	if err := e.Where(builder.In("issue_id", pullIssues)).Asc("id").Find(&issueLabels); err != nil {
		return nil, err
	}
	var comments []*issues_model.Comment
	if err := e.Where(builder.In("issue_id", pullIssues).And(builder.NotIn("type", skippedCommentTypes))).
		Asc("id").Find(&comments); err != nil {
		return nil, err
	}
	var reviews []*issues_model.Review
	// a team's review request names a team of this instance, which a restore can't map
	if err := e.Where(builder.In("issue_id", pullIssues).And(builder.Eq{"reviewer_team_id": 0})).Asc("id").Find(&reviews); err != nil {
		return nil, err
	}
	var tasks []*issues_model.PullTask
	if err := e.Where(builder.In("issue_id", pullIssues)).Asc("id").Find(&tasks); err != nil {
		return nil, err
	}

	users := map[int64]bool{}
	author := func(posterID int64, originalAuthor string, originalAuthorID int64) Author {
		users[posterID] = true
		return Author{PosterID: posterID, OriginalAuthor: originalAuthor, OriginalAuthorID: originalAuthorID}
	}
	labelIDs, milestoneIDs := map[int64]bool{}, map[int64]bool{}
	byIssue := map[int64]*PullRequest{}
	for _, is := range issues {
		pr := pullByIssue[is.ID]
		if pr == nil {
			continue
		}
		p := &PullRequest{
			Number: is.Index, Author: author(is.PosterID, is.OriginalAuthor, is.OriginalAuthorID),
			Title: is.Title, Content: is.Content, IsClosed: is.IsClosed, IsLocked: is.IsLocked,
			Created: timeOf(is.CreatedUnix), Updated: timeOf(is.UpdatedUnix), Closed: optTime(is.ClosedUnix),
			MilestoneID: is.MilestoneID, HeadBranch: pr.HeadBranch, BaseBranch: pr.BaseBranch, MergeBase: pr.MergeBase,
			Flow: int(pr.Flow), HasMerged: pr.HasMerged, MergedCommitID: pr.MergedCommitID, MergerID: pr.MergerID,
		}
		if pr.HasMerged {
			p.Merged = optTime(pr.MergedUnix)
			users[pr.MergerID] = true
		}
		if pr.HeadRepoID != repo.ID {
			p.HeadRepository = DeletedFork
			if head, err := repo_model.GetRepositoryByIDIncludingTrashed(ctx, pr.HeadRepoID); err == nil {
				p.HeadRepository = head.FullName()
			}
		}
		milestoneIDs[is.MilestoneID] = true
		byIssue[is.ID] = p
		doc.PullRequests = append(doc.PullRequests, p)
	}
	for _, il := range issueLabels {
		if p := byIssue[il.IssueID]; p != nil {
			p.LabelIDs = append(p.LabelIDs, il.LabelID)
			labelIDs[il.LabelID] = true
		}
	}
	for _, c := range comments {
		p := byIssue[c.IssueID]
		if p == nil {
			continue
		}
		p.Comments = append(p.Comments, &Comment{
			ID: c.ID, Type: int(c.Type), Author: author(c.PosterID, c.OriginalAuthor, c.OriginalAuthorID),
			Content: c.Content, Created: timeOf(c.CreatedUnix), Updated: timeOf(c.UpdatedUnix), ReviewID: c.ReviewID,
			TreePath: c.TreePath, Line: c.Line, ExtraLinesCount: c.ExtraLinesCount, CommitSHA: c.CommitSHA,
			Patch: c.Patch, Invalidated: c.Invalidated, ResolveDoerID: c.ResolveDoerID, LabelID: c.LabelID,
			MilestoneID: c.MilestoneID, OldMilestoneID: c.OldMilestoneID, AssigneeID: c.AssigneeID,
			RemovedAssignee: c.RemovedAssignee, OldTitle: c.OldTitle, NewTitle: c.NewTitle, OldRef: c.OldRef, NewRef: c.NewRef,
		})
		users[c.ResolveDoerID], users[c.AssigneeID] = true, true
		labelIDs[c.LabelID], milestoneIDs[c.MilestoneID], milestoneIDs[c.OldMilestoneID] = true, true, true
	}
	for _, r := range reviews {
		if p := byIssue[r.IssueID]; p != nil {
			p.Reviews = append(p.Reviews, &Review{
				ID: r.ID, Type: int(r.Type), Author: author(r.ReviewerID, r.OriginalAuthor, r.OriginalAuthorID),
				Content: r.Content, Official: r.Official, CommitID: r.CommitID, MergeBase: r.MergeBase, Stale: r.Stale,
				Dismissed: r.Dismissed, Advisory: r.Advisory, Created: timeOf(r.CreatedUnix), Updated: timeOf(r.UpdatedUnix),
			})
		}
	}
	for _, t := range tasks {
		if p := byIssue[t.IssueID]; p != nil {
			p.Tasks = append(p.Tasks, &Task{
				Content: t.Content, CreatorID: t.CreatorID, AssigneeID: t.AssigneeID, CommentID: t.CommentID,
				IsDone: t.IsDone, Created: timeOf(t.CreatedUnix), Updated: timeOf(t.UpdatedUnix),
			})
			users[t.CreatorID], users[t.AssigneeID] = true, true
		}
	}

	if err := exportUsers(ctx, doc, users); err != nil {
		return nil, err
	}
	if err := exportLabels(ctx, doc, labelIDs); err != nil {
		return nil, err
	}
	if err := exportMilestones(ctx, doc, repo.ID, milestoneIDs); err != nil {
		return nil, err
	}
	if err := exportRefs(ctx, repo, doc); err != nil {
		return nil, err
	}
	return doc, repo_model.RecordRepo(ctx, "repo.pulls.exported", repo, map[string]any{
		"counts": map[string]any{"pull_requests": len(doc.PullRequests)},
	})
}

func positiveIDs(set map[int64]bool) []int64 {
	ids := make([]int64, 0, len(set))
	for id := range set {
		if id > 0 {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func exportUsers(ctx context.Context, doc *Document, set map[int64]bool) error {
	users, err := user_model.GetUsersByIDs(ctx, positiveIDs(set))
	if err != nil {
		return err
	}
	for _, u := range users {
		doc.Users = append(doc.Users, &User{ID: u.ID, Name: u.Name})
	}
	slices.SortFunc(doc.Users, func(a, b *User) int { return int(a.ID - b.ID) })
	return nil
}

func exportLabels(ctx context.Context, doc *Document, set map[int64]bool) error {
	var labels []*issues_model.Label
	if err := db.GetEngine(ctx).In("id", positiveIDs(set)).Asc("id").Find(&labels); err != nil {
		return err
	}
	for _, l := range labels {
		doc.Labels = append(doc.Labels, &Label{
			ID: l.ID, Org: l.OrgID != 0, Name: l.Name, Color: l.Color, Description: l.Description, Exclusive: l.Exclusive,
		})
	}
	return nil
}

func exportMilestones(ctx context.Context, doc *Document, repoID int64, set map[int64]bool) error {
	var milestones []*issues_model.Milestone
	if err := db.GetEngine(ctx).Where("repo_id = ?", repoID).In("id", positiveIDs(set)).Asc("id").Find(&milestones); err != nil {
		return err
	}
	for _, m := range milestones {
		doc.Milestones = append(doc.Milestones, &Milestone{
			ID: m.ID, Name: m.Name, Content: m.Content, IsClosed: m.IsClosed, Created: timeOf(m.CreatedUnix),
			Deadline: optTime(m.DeadlineUnix), Closed: optTime(m.ClosedDateUnix),
		})
	}
	return nil
}

// exportRefs sets each pull request's HeadCommit from refs/pull/<n>/head and bundles the heads' objects that no
// branch or tag reaches.
func exportRefs(ctx context.Context, repo *repo_model.Repository, doc *Document) error {
	stdout, _, runErr := git.NewCommand(ctx, "for-each-ref", "--format=%(objectname) %(refname)").
		AddDynamicArguments(git.PullPrefix).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
	if runErr != nil {
		return runErr
	}
	heads := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		if sha, ref, ok := strings.Cut(line, " "); ok {
			heads[ref] = sha
		}
	}
	var refs []string
	for _, p := range doc.PullRequests {
		ref := fmt.Sprintf("%s%d/head", git.PullPrefix, p.Number)
		if sha, ok := heads[ref]; ok {
			p.HeadCommit = sha
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		return nil
	}
	tmp, err := os.MkdirTemp("", "pull-export")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, "refs.bundle")
	var stderr bytes.Buffer
	if err := git.NewCommand(ctx, "bundle", "create", "--quiet").AddDynamicArguments(file).
		AddArguments("--stdin", "--not", "--branches", "--tags").
		Run(&git.RunOpts{Dir: repo.RepoPath(), Stdin: strings.NewReader(strings.Join(refs, "\n") + "\n"), Stderr: &stderr}); err != nil {
		// git refuses to write a bundle without objects: every head is reachable from a branch or tag
		if strings.Contains(stderr.String(), "empty bundle") {
			return nil
		}
		return fmt.Errorf("git bundle create: %w: %s", err, stderr.String())
	}
	bundle, err := os.ReadFile(file)
	doc.RefsBundle = bundle
	return err
}
