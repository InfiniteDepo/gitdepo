// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package pullexport

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"forgejo.org/models"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/container"
	"forgejo.org/modules/git"
	issue_indexer "forgejo.org/modules/indexer/issues"
	"forgejo.org/modules/log"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	pull_service "forgejo.org/services/pull"
)

// Report says what Import did.
type Report struct {
	Imported []int64 `json:"imported"`
	// Skipped are the numbers the repository already uses: those pull requests are left as they are.
	Skipped []int64 `json:"skipped"`
	// GhostUsers are the users of the document this instance doesn't have with the same ID and name: their
	// content is kept under the ghost user, with their name as the original author.
	GhostUsers []string `json:"ghost_users"`
	// MissingHeads are pull requests whose head commit is neither in the repository nor in the document's bundle.
	MissingHeads      []int64 `json:"missing_heads"`
	LabelsCreated     int     `json:"labels_created"`
	MilestonesCreated int     `json:"milestones_created"`
}

func ts(t time.Time) timeutil.TimeStamp {
	if t.IsZero() {
		return 0
	}
	return timeutil.TimeStamp(t.Unix())
}

func optTS(t *time.Time) timeutil.TimeStamp {
	if t == nil {
		return 0
	}
	return ts(*t)
}

// importer maps the document's IDs to the restored repository's.
type importer struct {
	ctx          context.Context
	repo         *repo_model.Repository
	objectFormat git.ObjectFormat
	report       *Report
	users        map[int64]int64  // document user ID → user ID; absent = ghost
	names        map[int64]string // document user ID → name
	labels       map[int64]*issues_model.Label
	milestones   map[int64]int64
}

// Import restores the pull requests of doc into repo, a restored repository: with their numbers, authors (by ID
// and name, else by name, else the ghost user with the name kept) and timestamps. A number the repository already
// uses is skipped, so an import can be run again. Labels and milestones are matched by name, and created when
// missing.
func Import(ctx context.Context, repo *repo_model.Repository, doc *Document) (*Report, error) {
	if doc.Format != Format || doc.Version != Version {
		return nil, util.NewInvalidArgumentErrorf("not a %s document of version %d", Format, Version)
	}
	if doc.ObjectFormat != "" && doc.ObjectFormat != repo.ObjectFormatName {
		return nil, util.NewInvalidArgumentErrorf("the document's object format %q is not the repository's", doc.ObjectFormat)
	}
	for _, p := range doc.PullRequests {
		if p.Number <= 0 || !git.IsValidRefPattern(p.BaseBranch) || (p.HeadBranch != "" && !git.IsValidRefPattern(p.HeadBranch)) {
			return nil, util.NewInvalidArgumentErrorf("pull request %d has an invalid number or branch", p.Number)
		}
	}

	objectFormat := git.ObjectFormatFromName(repo.ObjectFormatName)
	if objectFormat == nil {
		return nil, fmt.Errorf("unknown object format %q", repo.ObjectFormatName)
	}
	ctx, release, err := repo_module.LockWrite(ctx, repo)
	if err != nil {
		return nil, err
	}
	defer release()

	im := &importer{
		ctx: ctx, repo: repo, objectFormat: objectFormat,
		report: &Report{Imported: []int64{}, Skipped: []int64{}, GhostUsers: []string{}, MissingHeads: []int64{}},
		users:  map[int64]int64{}, names: map[int64]string{},
	}
	if err := im.mapUsers(doc.Users); err != nil {
		return nil, err
	}
	var numbers []int64
	if err := db.GetEngine(ctx).Table("issue").Where("repo_id = ?", repo.ID).Cols("`index`").Find(&numbers); err != nil {
		return nil, err
	}
	taken := container.SetOf(numbers...)
	var pulls []*PullRequest
	for _, p := range doc.PullRequests {
		if taken.Contains(p.Number) {
			im.report.Skipped = append(im.report.Skipped, p.Number)
		} else {
			pulls = append(pulls, p)
		}
	}
	if len(pulls) == 0 {
		return im.report, nil
	}
	if err := im.unbundle(doc.RefsBundle); err != nil {
		return nil, err
	}
	refs := im.setHeads(pulls)

	var inserted []*issues_model.PullRequest
	err = db.WithTx(ctx, func(ctx context.Context) error {
		im.ctx = ctx
		if err := im.mapLabels(doc.Labels); err != nil {
			return err
		}
		if err := im.mapMilestones(doc.Milestones); err != nil {
			return err
		}
		for _, p := range pulls {
			pr, err := im.insertPull(p)
			if err != nil {
				return fmt.Errorf("pull request %d: %w", p.Number, err)
			}
			inserted = append(inserted, pr)
			im.report.Imported = append(im.report.Imported, p.Number)
		}
		if err := issues_model.RecalculateIssueIndexForRepo(ctx, repo.ID); err != nil {
			return err
		}
		if err := models.UpdateRepoStats(ctx, repo.ID); err != nil {
			return err
		}
		return repo_model.RecordRepo(ctx, "repo.pulls.imported", repo, map[string]any{"counts": map[string]any{
			"imported": len(im.report.Imported), "skipped": len(im.report.Skipped), "ghost_users": len(im.report.GhostUsers),
		}})
	})
	if err != nil {
		for _, ref := range refs {
			if _, _, err := git.NewCommand(ctx, "update-ref", "--no-deref", "-d").AddDynamicArguments(ref).RunStdString(&git.RunOpts{Dir: repo.RepoPath()}); err != nil {
				log.Error("removing %s of %s after a failed import: %v", ref, repo.FullName(), err)
			}
		}
		return nil, err
	}
	for _, pr := range inserted {
		if !pr.Issue.IsClosed {
			pull_service.AddToTaskQueue(ctx, pr)
		}
	}
	issue_indexer.UpdateRepoIndexer(ctx, repo.ID)
	slices.Sort(im.report.GhostUsers)
	return im.report, nil
}

func (im *importer) mapUsers(users []*User) error {
	for _, u := range users {
		im.names[u.ID] = u.Name
		// only the same account: ID and name must both match, a name alone may be someone else here
		if found, err := user_model.GetUserByID(im.ctx, u.ID); err == nil && strings.EqualFold(found.Name, u.Name) {
			im.users[u.ID] = found.ID
			continue
		} else if err != nil && !user_model.IsErrUserNotExist(err) {
			return err
		}
		im.report.GhostUsers = append(im.report.GhostUsers, u.Name)
	}
	return nil
}

// user maps a document user ID; an unknown user becomes the ghost user. IDs of zero and below (nobody, the ghost and
// Actions users, token identities) are kept.
func (im *importer) user(id int64) int64 {
	if id <= 0 {
		return id
	}
	if mapped, ok := im.users[id]; ok {
		return mapped
	}
	return user_model.GhostUserID
}

// optionalUser maps a user that may be absent (an assignee): an unknown one is dropped.
func (im *importer) optionalUser(id int64) int64 {
	if mapped := im.user(id); mapped != user_model.GhostUserID {
		return mapped
	}
	return 0
}

// author maps a poster: an unknown user becomes the ghost user with their name as the original author, which the
// timeline shows.
func (im *importer) author(a Author) (int64, string, int64) {
	if a.OriginalAuthor != "" {
		// a migrated post: its poster is the ghost user, whatever ID the document holds
		return user_model.GhostUserID, a.OriginalAuthor, a.OriginalAuthorID
	}
	if a.PosterID <= 0 {
		return a.PosterID, "", 0
	}
	if mapped, ok := im.users[a.PosterID]; ok {
		return mapped, "", 0
	}
	// a user the exporting instance had deleted already is the ghost user there too
	return user_model.GhostUserID, im.names[a.PosterID], 0
}

// headRepoID is the repository the head branch of p is in: the fork if it exists here, else none, never the base
// repository, whose branch of that name is another one.
func (im *importer) headRepoID(p *PullRequest) int64 {
	if p.HeadRepository == "" {
		return im.repo.ID
	}
	if fork, err := repo_model.GetRepositoryByFullName(im.ctx, p.HeadRepository); err == nil {
		return fork.ID
	}
	return 0
}

func (im *importer) sha(s string) string {
	if im.objectFormat.IsValid(s) {
		return s
	}
	return ""
}

// unbundle adds the objects of the document's refs bundle to the repository; it changes no ref.
func (im *importer) unbundle(bundle []byte) error {
	if len(bundle) == 0 {
		return nil
	}
	tmp, err := os.MkdirTemp("", "pull-import")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	file := filepath.Join(tmp, "refs.bundle")
	if err := os.WriteFile(file, bundle, 0o600); err != nil {
		return err
	}
	dir := im.repo.RepoPath()
	if _, stderr, err := git.NewCommand(im.ctx, "bundle", "verify", "--quiet").AddDynamicArguments(file).RunStdString(&git.RunOpts{Dir: dir}); err != nil {
		return util.NewInvalidArgumentErrorf("the refs bundle needs commits the repository lacks (restore its branches first): %s", strings.TrimSpace(stderr))
	}
	_, _, err = git.NewCommand(im.ctx, "bundle", "unbundle").AddDynamicArguments(file).RunStdString(&git.RunOpts{Dir: dir})
	return err
}

// setHeads points refs/pull/<n>/head at each pull request's head commit, when the repository has it, and returns the
// refs it set.
func (im *importer) setHeads(pulls []*PullRequest) []string {
	dir := im.repo.RepoPath()
	var refs []string
	for _, p := range pulls {
		head := im.sha(p.HeadCommit)
		if head == "" {
			im.report.MissingHeads = append(im.report.MissingHeads, p.Number)
			continue
		}
		if _, _, err := git.NewCommand(im.ctx, "cat-file", "-e").AddDynamicArguments(head + "^{commit}").RunStdString(&git.RunOpts{Dir: dir}); err != nil {
			im.report.MissingHeads = append(im.report.MissingHeads, p.Number)
			continue
		}
		ref := fmt.Sprintf("%s%d/head", git.PullPrefix, p.Number)
		if _, _, err := git.NewCommand(im.ctx, "update-ref", "--no-deref").AddDynamicArguments(ref, head).RunStdString(&git.RunOpts{Dir: dir}); err != nil {
			log.Error("setting %s of %s: %v", ref, im.repo.FullName(), err)
			im.report.MissingHeads = append(im.report.MissingHeads, p.Number)
			continue
		}
		refs = append(refs, ref)
		if err := git.LinkPullRequestRef(im.ctx, dir, p.Number); err != nil {
			log.Error("linking the Bitbucket ref of %s#%d: %v", im.repo.FullName(), p.Number, err)
		}
	}
	return refs
}

func (im *importer) mapLabels(labels []*Label) error {
	im.labels = map[int64]*issues_model.Label{}
	for _, l := range labels {
		existing := new(issues_model.Label)
		has, err := db.GetEngine(im.ctx).Where("repo_id = ? AND name = ?", im.repo.ID, l.Name).Get(existing)
		if err == nil && !has && l.Org {
			has, err = db.GetEngine(im.ctx).Where("org_id = ? AND name = ?", im.repo.OwnerID, l.Name).Get(existing)
		}
		if err != nil {
			return err
		}
		if !has {
			existing = &issues_model.Label{
				RepoID: im.repo.ID, Name: l.Name, Color: l.Color, Description: l.Description, Exclusive: l.Exclusive,
			}
			if err := issues_model.NewLabels(im.ctx, existing); err != nil {
				return err
			}
			im.report.LabelsCreated++
		}
		im.labels[l.ID] = existing
	}
	return nil
}

func (im *importer) mapMilestones(milestones []*Milestone) error {
	im.milestones = map[int64]int64{}
	for _, m := range milestones {
		existing := new(issues_model.Milestone)
		has, err := db.GetEngine(im.ctx).Where("repo_id = ? AND name = ?", im.repo.ID, m.Name).Get(existing)
		if err != nil {
			return err
		}
		if !has {
			existing = &issues_model.Milestone{
				RepoID: im.repo.ID, Name: m.Name, Content: m.Content, IsClosed: m.IsClosed, CreatedUnix: ts(m.Created),
				UpdatedUnix: ts(m.Created), DeadlineUnix: optTS(m.Deadline), ClosedDateUnix: optTS(m.Closed),
			}
			if err := issues_model.InsertMilestones(im.ctx, existing); err != nil {
				return err
			}
			im.report.MilestonesCreated++
		}
		im.milestones[m.ID] = existing.ID
	}
	return nil
}

func (im *importer) label(id int64) int64 {
	if l := im.labels[id]; l != nil {
		return l.ID
	}
	return 0
}

func (im *importer) insertPull(p *PullRequest) (*issues_model.PullRequest, error) {
	issue := &issues_model.Issue{
		RepoID: im.repo.ID, Repo: im.repo, Index: p.Number, IsPull: true, Title: util.TruncateRunes(p.Title, 255),
		Content: p.Content, IsClosed: p.IsClosed, IsLocked: p.IsLocked, MilestoneID: im.milestones[p.MilestoneID],
		CreatedUnix: ts(p.Created), UpdatedUnix: ts(p.Updated), ClosedUnix: optTS(p.Closed),
	}
	issue.PosterID, issue.OriginalAuthor, issue.OriginalAuthorID = im.author(p.Author)
	for _, id := range p.LabelIDs {
		if l := im.labels[id]; l != nil {
			issue.Labels = append(issue.Labels, l)
		}
	}
	pr := &issues_model.PullRequest{
		Issue: issue, Index: p.Number, HeadRepoID: im.headRepoID(p), BaseRepoID: im.repo.ID, HeadBranch: p.HeadBranch,
		BaseBranch: p.BaseBranch, MergeBase: im.sha(p.MergeBase), Flow: issues_model.PullRequestFlow(p.Flow),
		HasMerged: p.HasMerged, Status: issues_model.PullRequestStatusChecking,
	}
	if p.IsClosed {
		pr.Status = issues_model.PullRequestStatusMergeable
	}
	if p.HasMerged {
		pr.MergedCommitID, pr.MergerID, pr.MergedUnix = im.sha(p.MergedCommitID), im.user(p.MergerID), optTS(p.Merged)
	}
	if err := issues_model.InsertPullRequests(im.ctx, pr); err != nil {
		return nil, err
	}
	// NoAutoTime holds for one statement of a session only
	insert := func(bean any) error {
		_, err := db.GetEngine(im.ctx).NoAutoTime().Insert(bean)
		return err
	}

	reviews := map[int64]int64{}
	for _, r := range p.Reviews {
		review := &issues_model.Review{
			Type: issues_model.ReviewType(r.Type), IssueID: issue.ID, Content: r.Content, Official: r.Official,
			CommitID: im.sha(r.CommitID), MergeBase: im.sha(r.MergeBase), Stale: r.Stale, Dismissed: r.Dismissed,
			Advisory: r.Advisory, CreatedUnix: ts(r.Created), UpdatedUnix: ts(r.Updated),
		}
		review.ReviewerID, review.OriginalAuthor, review.OriginalAuthorID = im.author(r.Author)
		if err := insert(review); err != nil {
			return nil, err
		}
		reviews[r.ID] = review.ID
	}

	comments := map[int64]int64{}
	for _, c := range p.Comments {
		if slices.Contains(skippedCommentTypes, issues_model.CommentType(c.Type)) {
			continue
		}
		comment := &issues_model.Comment{
			Type: issues_model.CommentType(c.Type), IssueID: issue.ID, Content: c.Content, ReviewID: reviews[c.ReviewID],
			TreePath: c.TreePath, Line: c.Line, ExtraLinesCount: c.ExtraLinesCount, CommitSHA: im.sha(c.CommitSHA),
			Patch: c.Patch, Invalidated: c.Invalidated, ResolveDoerID: im.optionalUser(c.ResolveDoerID),
			LabelID: im.label(c.LabelID), MilestoneID: im.milestones[c.MilestoneID], OldMilestoneID: im.milestones[c.OldMilestoneID],
			AssigneeID: im.optionalUser(c.AssigneeID), RemovedAssignee: c.RemovedAssignee, OldTitle: c.OldTitle,
			NewTitle: c.NewTitle, OldRef: c.OldRef, NewRef: c.NewRef, CreatedUnix: ts(c.Created), UpdatedUnix: ts(c.Updated),
		}
		comment.PosterID, comment.OriginalAuthor, comment.OriginalAuthorID = im.author(c.Author)
		if err := insert(comment); err != nil {
			return nil, err
		}
		comments[c.ID] = comment.ID
	}

	for _, t := range p.Tasks {
		task := &issues_model.PullTask{
			IssueID: issue.ID, CommentID: comments[t.CommentID], Content: util.TruncateRunes(t.Content, 255),
			CreatorID: im.user(t.CreatorID), AssigneeID: im.optionalUser(t.AssigneeID), IsDone: t.IsDone,
			CreatedUnix: ts(t.Created), UpdatedUnix: ts(t.Updated),
		}
		if err := insert(task); err != nil {
			return nil, err
		}
	}
	return pr, issues_model.UpdateIssueNumComments(im.ctx, issue.ID)
}
