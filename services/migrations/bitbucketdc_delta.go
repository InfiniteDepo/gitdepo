// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"forgejo.org/models"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	issue_indexer "forgejo.org/modules/indexer/issues"
	"forgejo.org/modules/log"
	base "forgejo.org/modules/migration"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	"forgejo.org/services/pull"
)

// BitbucketUpdated is the status of the pull requests of a repository imported before that a later run updated.
const BitbucketUpdated = "updated"

// bitbucketDeltaRef is where a delta run fetches the pull request heads to, for as long as it runs.
const bitbucketDeltaRef = git.BitbucketDeltaPrefix

func gitRefCommit(ctx context.Context, repo *repo_model.Repository, ref string) (string, error) {
	out, _, err := git.NewCommand(ctx, "rev-parse", "--verify", "--quiet").AddDynamicArguments(ref + "^{commit}").RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
	return strings.TrimSpace(out), err
}

// bitbucketDelta is a later run over the pull requests of an imported repository.
type bitbucketDelta struct {
	ctx      context.Context
	doer     *user_model.User
	repo     *repo_model.Repository
	g        *GiteaLocalUploader
	updated  int // pull requests changed in place
	created  int // new pull requests
	baseline int // pull requests imported before the import recorded them, recorded as they are
	conflict map[int64][]string
	// stateKept: pull requests whose Bitbucket state wasn't applied
	stateKept map[int64]bool
}

func (x *bitbucketDelta) refuse(number int64, format string, args ...any) {
	x.conflict[number] = append(x.conflict[number], fmt.Sprintf(format, args...))
}

// keepState refuses Bitbucket's state of a pull request: its merge, decline and reopen entries wait with it.
func (x *bitbucketDelta) keepState(number int64, reason string) {
	x.refuse(number, "%s", reason)
	x.stateKept[number] = true
}

// importBitbucketDelta reads again the pull requests of an imported repository that changed in Bitbucket since the
// last run (by updatedDate, from the origin's cursor) and updates them in place, keyed by their Bitbucket IDs: title,
// description, state, head, comments, tasks and reviewer states, and imports the new ones. A change that meets one
// made in gitdepo since is not applied and is reported, with the pull request as partial; so is a pull request deleted
// in Bitbucket. When no pull request changed it moves only its cursor.
func importBitbucketDelta(ctx context.Context, doer *user_model.User, run *BitbucketDataCenterDownloader, report *BitbucketImportReport, ritem *BitbucketImportItem, token string) error {
	repo := ritem.repo
	origin, err := repo_model.GetBitbucketOrigin(ctx, repo.ID)
	if err != nil || origin == nil {
		return err
	}
	d := newBitbucketDataCenterDownloader(ctx, run.baseURL, ritem.key, ritem.slug, token)
	listed, err := callAPIPaged[bitbucketPullRequest](d, fmt.Sprintf("api/1.0/projects/%s/repos/%s/pull-requests", ritem.key, ritem.slug), url.Values{"state": {"ALL"}})
	if err != nil {
		return err
	}
	// every pull request changed after the listing started has a later updatedDate than since: the next run starts
	// there, never at the latest updatedDate read (a pull request read early and changed later would be missed)
	since := bitbucketListedSince(d.firstDate)
	pulls, err := repo_model.GetBitbucketImportedPulls(ctx, repo.ID)
	if err != nil {
		return err
	}
	x := &bitbucketDelta{ctx: ctx, doer: doer, repo: repo, conflict: map[int64][]string{}, stateKept: map[int64]bool{}}
	defer func() { addBitbucketDeltaReport(report, ritem, x) }()
	if err := x.reportDeleted(pulls, listed); err != nil {
		return err
	}
	cursor := func(at int64) error {
		if at <= origin.PullUpdated {
			return nil
		}
		origin.PullUpdated = at
		return repo_model.SetBitbucketPullUpdated(context.WithoutCancel(ctx), repo.ID, at)
	}
	// the same millisecond again: a pull request changed right at the cursor is read once more
	changed := slices.DeleteFunc(listed, func(pr bitbucketPullRequest) bool { return pr.UpdatedDate < origin.PullUpdated })
	slices.SortStableFunc(changed, func(a, b bitbucketPullRequest) int {
		return cmp.Or(cmp.Compare(a.UpdatedDate, b.UpdatedDate), cmp.Compare(a.ID, b.ID))
	})
	if len(changed) == 0 {
		if leftover, err := hasBitbucketDeltaRefs(ctx, repo); err != nil {
			return err
		} else if !leftover {
			return cursor(since)
		}
	}

	ctx, release, err := repo_module.LockWrite(withBitbucketRecord(ctx), repo)
	if err != nil {
		return err
	}
	defer release()
	x.ctx = ctx
	// registered before the fetch, so a failed one leaves nothing either
	defer func() {
		if err := dropBitbucketDeltaRefs(context.WithoutCancel(ctx), repo); err != nil {
			report.Items = append(report.Items, &BitbucketImportItem{Kind: "pull_requests", Bitbucket: ritem.Bitbucket, Name: ritem.Name, Status: BitbucketFailed, Reason: "removing the fetched heads under " + bitbucketDeltaRef + " failed: " + err.Error()})
		}
	}()
	if err := dropBitbucketDeltaRefs(ctx, repo); err != nil { // of a run that died
		return err
	}
	if len(changed) == 0 {
		return cursor(since)
	}
	if err := fetchBitbucketPullHeads(ctx, repo, ritem.OldHTTP, token); err != nil {
		return err
	}

	g := NewGiteaLocalUploader(ctx, doer, repo.OwnerName, repo.Name)
	g.gitServiceType = structs.BitbucketDataCenterService
	if err := g.openRepo(repo); err != nil {
		return err
	}
	defer g.Close()
	g.EnableCommentReplyTo()
	x.g = g

	defer func() { // whatever was written
		if x.created > 0 { // the numbers are Bitbucket's: the next one gitdepo gives follows them
			if err := issues_model.RecalculateIssueIndexForRepo(ctx, repo.ID); err != nil {
				log.Error("Bitbucket import: issue index of %s: %v", repo.FullName(), err)
			}
		}
		if x.updated+x.created > 0 {
			if err := models.UpdateRepoStats(ctx, repo.ID); err != nil {
				log.Error("Bitbucket import: statistics of %s: %v", repo.FullName(), err)
			}
		}
	}()
	for _, raw := range changed {
		pr, err := d.convertPullRequest(raw)
		if err != nil {
			return err
		}
		if row := pulls[raw.ID]; row != nil {
			err = x.update(row, pr)
		} else {
			err = x.create(pr)
		}
		if err != nil {
			return fmt.Errorf("pull request #%d: %w", raw.ID, err)
		}
		// past each pull request done, so a failure later reads it no more, but never past the listing's start
		if err := cursor(min(raw.UpdatedDate, since)); err != nil {
			return err
		}
	}
	return cursor(since)
}

// bitbucketDeletedPull is the Source of an imported pull request deleted in Bitbucket since: reported once.
const bitbucketDeletedPull = "deleted"

// reportDeleted reports the imported pull requests Bitbucket no longer lists, once each; gitdepo keeps them.
func (x *bitbucketDelta) reportDeleted(pulls map[int64]*repo_model.BitbucketImported, listed []bitbucketPullRequest) error {
	ids := map[int64]bool{}
	for _, pr := range listed {
		ids[pr.ID] = true
	}
	for id, row := range pulls {
		if ids[id] || row.Source == bitbucketDeletedPull {
			continue
		}
		x.refuse(id, "deleted in Bitbucket: kept in gitdepo")
		row.Source = bitbucketDeletedPull
		if err := repo_model.SaveBitbucketImported(x.ctx, row); err != nil {
			return err
		}
	}
	return nil
}

func addBitbucketDeltaReport(report *BitbucketImportReport, ritem *BitbucketImportItem, x *bitbucketDelta) {
	if x.updated+x.created+x.baseline > 0 {
		reason := fmt.Sprintf("%d updated, %d new", x.updated, x.created)
		if x.baseline > 0 {
			reason += fmt.Sprintf(", %d imported by an earlier version taken as they are: later changes in Bitbucket update them", x.baseline)
		}
		report.Items = append(report.Items, &BitbucketImportItem{
			Kind: "pull_requests", Bitbucket: ritem.Bitbucket, Name: ritem.Name, Status: BitbucketUpdated, Reason: reason,
		})
	}
	numbers := make([]int64, 0, len(x.conflict))
	for n := range x.conflict {
		numbers = append(numbers, n)
	}
	slices.Sort(numbers)
	for _, n := range numbers {
		report.Items = append(report.Items, &BitbucketImportItem{
			Kind: "pull_request", Bitbucket: fmt.Sprintf("%s #%d", ritem.Bitbucket, n), Name: fmt.Sprintf("%s#%d", ritem.Name, n),
			Status: BitbucketPartial, Reason: util.StripControl(strings.Join(x.conflict[n], "; ")),
		})
	}
}

// fetchBitbucketPullHeads fetches the heads of the open pull requests (Bitbucket keeps refs/pull-requests/<n>/from
// only for them) under bitbucketDeltaRef. Only the objects are new: no branch or tag of the repository changes.
func fetchBitbucketPullHeads(ctx context.Context, repo *repo_model.Repository, cloneURL, token string) error {
	cmd, env, err := bitbucketRemote(ctx, cloneURL, token)
	if err != nil {
		return err
	}
	if _, err := runBitbucketRemote(repo, cmd.AddArguments("fetch", "--no-tags", "--quiet").
		AddDashesAndList(cloneURL, "+"+git.PullRequestsPrefix+"*/from:"+bitbucketDeltaRef+"pulls/*"), env); err != nil {
		return fmt.Errorf("fetching the pull request heads: %w", err)
	}
	return nil
}

func hasBitbucketDeltaRefs(ctx context.Context, repo *repo_model.Repository) (bool, error) {
	out, _, err := git.NewCommand(ctx, "for-each-ref", "--count=1", "--format=%(refname)").AddDynamicArguments(bitbucketDeltaRef).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
	return out != "", err
}

func dropBitbucketDeltaRefs(ctx context.Context, repo *repo_model.Repository) error {
	out, _, err := git.NewCommand(ctx, "for-each-ref", "--format=delete %(refname)").AddDynamicArguments(bitbucketDeltaRef).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
	if err != nil || out == "" {
		return err
	}
	_, _, err = git.NewCommand(ctx, "update-ref", "--stdin").RunStdString(&git.RunOpts{Dir: repo.RepoPath(), Stdin: strings.NewReader(out)})
	return err
}

// create imports a pull request new in Bitbucket as the first run does, unless gitdepo has its number.
func (x *bitbucketDelta) create(pr *base.PullRequest) error {
	var issue issues_model.Issue
	if has, err := db.GetEngine(x.ctx).Where("repo_id = ? AND `index` = ?", x.repo.ID, pr.Number).Get(&issue); err != nil {
		return err
	} else if has && issue.IsPull && issue.CreatedUnix == timeutil.TimeStamp(pr.Created.Unix()) {
		return x.recordBaseline(&issue, pr) // imported by a version that didn't record what it wrote
	} else if has {
		x.refuse(pr.Number, "not imported: gitdepo has an issue or pull request with its number")
		return nil
	}
	if err := x.setDeltaHead(pr); err != nil {
		return err
	}
	prCtx := pr.Context.(*bitbucketPRContext)
	if err := x.g.CreatePullRequests(pr); err != nil {
		return err
	}
	if err := x.g.CreateComments(prCtx.comments...); err != nil {
		return err
	}
	if err := x.g.CreateReviews(prCtx.reviews...); err != nil {
		return err
	}
	x.created++
	return nil
}

// setDeltaHead takes the head of an open pull request from the fetched heads: fetched after the list was read, it is
// the newer one when the pull request moved meanwhile (the next run reads it again, by its updatedDate).
func (x *bitbucketDelta) setDeltaHead(pr *base.PullRequest) error {
	if fetched, err := gitRefCommit(x.ctx, x.repo, fmt.Sprintf("%spulls/%d", bitbucketDeltaRef, pr.Number)); err == nil {
		pr.Head.SHA = fetched
	}
	return nil
}

// recordBaseline records a pull request an earlier version imported, as it is in Bitbucket and in gitdepo now, and
// changes nothing: later changes in Bitbucket update it. Its comments are recorded without their gitdepo comment, so
// an edit or a deletion of one in Bitbucket is reported, and only new ones are added.
func (x *bitbucketDelta) recordBaseline(issue *issues_model.Issue, pr *base.PullRequest) error {
	gpr, err := issues_model.GetPullRequestByIssueIDWithNoAttributes(x.ctx, issue.ID)
	if err != nil {
		return err
	}
	head, _ := gitRefCommit(x.ctx, x.repo, gpr.GetGitRefName())
	prCtx := pr.Context.(*bitbucketPRContext)
	err = db.WithTx(x.ctx, func(ctx context.Context) error {
		if err := repo_model.SaveBitbucketImported(ctx, &repo_model.BitbucketImported{
			RepoID: x.repo.ID, IssueID: issue.ID, Kind: repo_model.BitbucketImportedPull, BitbucketID: pr.Number, LocalID: issue.ID,
			Source: bitbucketPullSource(prCtx.pr), Local: bitbucketPullLocal(issue, gpr, head),
		}); err != nil {
			return err
		}
		save := func(id int64, text, task string) error {
			return repo_model.SaveBitbucketImported(ctx, &repo_model.BitbucketImported{
				RepoID: x.repo.ID, IssueID: issue.ID, Kind: repo_model.BitbucketImportedComment, BitbucketID: id, Source: bitbucketCommentDigest(text, task),
			})
		}
		for _, c := range prCtx.comments {
			if err := save(c.Index, c.Content, c.Task); err != nil {
				return err
			}
		}
		for _, r := range prCtx.reviews {
			for _, c := range r.Comments {
				if err := save(c.ID, c.Content, c.Task); err != nil {
					return err
				}
			}
		}
		for _, r := range prCtx.pr.Reviewers {
			// the reviewer's latest review in gitdepo stands for their state: only reviews after it are local ones
			who := issues_model.Review{}
			if err := x.g.remapUser(&base.Review{ReviewerID: r.User.ID, ReviewerName: r.User.Name}, &who); err != nil {
				return err
			}
			var latest issues_model.Review
			if _, err := reviewsOf(ctx, issue.ID, 0, &who).Desc("id").Get(&latest); err != nil {
				return err
			}
			if err := repo_model.SaveBitbucketImported(ctx, &repo_model.BitbucketImported{
				RepoID: x.repo.ID, IssueID: issue.ID, Kind: repo_model.BitbucketImportedReviewer, BitbucketID: r.User.ID, LocalID: latest.ID, Source: bitbucketReviewerState(r.Status),
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		x.baseline++
	}
	return err
}

// reviewsOf selects the verdicts and review requests of the identity who on the issue after the review afterID.
func reviewsOf(ctx context.Context, issueID, afterID int64, who *issues_model.Review) db.Engine {
	sess := db.GetEngine(ctx).Where("issue_id = ? AND id > ?", issueID, afterID).In("type", issues_model.ReviewTypeApprove, issues_model.ReviewTypeReject, issues_model.ReviewTypeRequest)
	if who.ReviewerID != 0 {
		return sess.And("reviewer_id = ?", who.ReviewerID)
	}
	return sess.And("original_author_id = ?", who.OriginalAuthorID)
}

// update updates an imported pull request in place.
func (x *bitbucketDelta) update(row *repo_model.BitbucketImported, pr *base.PullRequest) error {
	issue, err := issues_model.GetIssueByID(x.ctx, row.LocalID)
	if issues_model.IsErrIssueNotExist(err) {
		x.refuse(pr.Number, "deleted in gitdepo: Bitbucket's changes not applied")
		return nil
	} else if err != nil {
		return err
	}
	issue.Repo = x.repo
	gpr, err := issues_model.GetPullRequestByIssueIDWithNoAttributes(x.ctx, issue.ID)
	if err != nil {
		return err
	}
	gpr.Issue = issue
	x.g.issues[issue.Index] = issue
	x.g.prCache[issue.ID] = gpr
	prCtx := pr.Context.(*bitbucketPRContext)

	changed, err := x.updateFields(row, issue, gpr, pr, prCtx.pr)
	if err != nil {
		return err
	}
	n, err := x.updateComments(issue, gpr, pr.Number, prCtx)
	if err != nil {
		return err
	}
	m, err := x.updateReviewers(issue, prCtx.pr)
	if err != nil {
		return err
	}
	if changed || n+m > 0 {
		x.updated++
	}
	return nil
}

// errBitbucketChangedMeanwhile: gitdepo's row changed after the delta read it.
var errBitbucketChangedMeanwhile = errors.New("changed in gitdepo meanwhile")

// updateFields applies Bitbucket's title, description, state and head when they changed there and not in gitdepo. Each
// write is conditional on what the digest was checked against, so a change made in gitdepo meanwhile is never
// overwritten.
func (x *bitbucketDelta) updateFields(row *repo_model.BitbucketImported, issue *issues_model.Issue, gpr *issues_model.PullRequest, pr *base.PullRequest, raw bitbucketPullRequest) (bool, error) {
	source := bitbucketPullSource(raw)
	if source == row.Source {
		return false, nil
	}
	oldHead, _ := gitRefCommit(x.ctx, x.repo, gpr.GetGitRefName())
	if bitbucketPullLocal(issue, gpr, oldHead) != row.Local {
		x.keepState(pr.Number, "the title, description, state or head changed in gitdepo: Bitbucket's changes to them not applied")
		return false, nil
	}
	if gpr.HasMerged && !pr.Merged {
		x.keepState(pr.Number, "merged in gitdepo, but no longer merged in Bitbucket: not changed")
		return false, nil
	}

	head, moved := oldHead, false
	if pr.Head.SHA != "" && pr.Head.SHA != oldHead {
		if err := x.setDeltaHead(pr); err != nil {
			return false, err
		}
		if _, err := gitRefCommit(x.ctx, x.repo, pr.Head.SHA); err != nil {
			// retried by the next run that reads the pull request: its digest keeps the head gitdepo has
			x.refuse(pr.Number, "the new head commit isn't in Bitbucket's pull request refs any more: the head is kept")
			kept := raw
			kept.FromRef.LatestCommit = oldHead
			source = bitbucketPullSource(kept)
		} else if err := x.moveHead(gpr, oldHead, pr.Head.SHA); err != nil {
			x.keepState(pr.Number, "the head changed in gitdepo meanwhile: Bitbucket's changes to the title, description, state or head not applied")
			return false, nil
		} else {
			head, moved = pr.Head.SHA, true
		}
	}
	old := *issue
	issue.Title = migratedPullTitle(pr.Title, pr.IsDraft)
	issue.Content = pr.Content
	issue.IsClosed = pr.State == "closed"
	issue.ClosedUnix = 0
	if pr.Closed != nil {
		issue.ClosedUnix = timeutil.TimeStamp(pr.Closed.Unix())
	}
	issue.UpdatedUnix = timeutil.TimeStamp(pr.Updated.Unix())
	merge := pr.Merged && !gpr.HasMerged
	err := db.WithTx(x.ctx, func(ctx context.Context) error {
		n, err := db.GetEngine(ctx).ID(issue.ID).Where("name = ? AND content = ? AND is_closed = ?", old.Title, old.Content, old.IsClosed).
			Cols("name", "content", "is_closed", "closed_unix", "updated_unix").NoAutoTime().Update(issue)
		if err != nil {
			return err
		} else if n != 1 {
			return errBitbucketChangedMeanwhile
		}
		merged := *gpr
		if merge {
			merged.HasMerged, merged.MergedCommitID, merged.MergerID = true, pr.MergeCommitSHA, x.doer.ID
			if pr.MergedTime != nil {
				merged.MergedUnix = timeutil.TimeStamp(pr.MergedTime.Unix())
			}
		}
		// conditional also when nothing merges: the row read is the row written against
		if n, err := db.GetEngine(ctx).ID(gpr.ID).Where("has_merged = ?", gpr.HasMerged).Cols("has_merged", "merged_commit_id", "merger_id", "merged_unix").NoAutoTime().Update(&merged); err != nil {
			return err
		} else if n != 1 {
			return errBitbucketChangedMeanwhile
		}
		*gpr = merged
		row.Source, row.Local = source, bitbucketPullLocal(issue, gpr, head)
		return repo_model.SaveBitbucketImported(ctx, row)
	})
	if err != nil {
		*issue = old
		if moved {
			if rerr := x.moveHead(gpr, head, oldHead); rerr != nil {
				log.Error("Bitbucket import: putting back the head of %s#%d: %v", x.repo.FullName(), pr.Number, rerr)
			}
		}
		if errors.Is(err, errBitbucketChangedMeanwhile) {
			x.keepState(pr.Number, "the title, description or state changed in gitdepo meanwhile: Bitbucket's changes to them not applied")
			return false, nil
		}
		return false, err
	}
	issue_indexer.UpdateIssueIndexer(x.ctx, issue.ID)
	if !gpr.HasMerged {
		pull.AddToTaskQueue(x.ctx, gpr)
	}
	// a head that couldn't be applied alone isn't an update
	return moved || merge || old.Title != issue.Title || old.Content != issue.Content || old.IsClosed != issue.IsClosed, nil
}

// moveHead moves the pull request's head ref from old to head, unless it no longer is at old.
func (x *bitbucketDelta) moveHead(gpr *issues_model.PullRequest, old, head string) error {
	cmd := git.NewCommand(x.ctx, "update-ref", "--no-deref").AddDynamicArguments(gpr.GetGitRefName(), head)
	if old != "" {
		cmd.AddDynamicArguments(old)
	}
	_, _, err := cmd.RunStdString(&git.RunOpts{Dir: x.repo.RepoPath()})
	return err
}

// bitbucketCurrent is a comment as Bitbucket has it now.
type bitbucketCurrent struct {
	text, task string
}

// updateComments applies the comments changed, deleted and added in Bitbucket, and returns how many it changed.
func (x *bitbucketDelta) updateComments(issue *issues_model.Issue, gpr *issues_model.PullRequest, number int64, prCtx *bitbucketPRContext) (int, error) {
	rows, err := repo_model.FindBitbucketImported(x.ctx, issue.ID, repo_model.BitbucketImportedComment)
	if err != nil {
		return 0, err
	}
	current := map[int64]bitbucketCurrent{}
	var plain []*base.Comment
	for _, c := range prCtx.comments {
		if c.Index < 0 && x.stateKept[number] && rows[c.Index] == nil {
			continue // a merge, decline or reopen entry of a state not applied: read again with it
		}
		current[c.Index] = bitbucketCurrent{c.Content, c.Task}
		if rows[c.Index] == nil {
			plain = append(plain, c)
		}
	}
	var inline []*base.Review
	for _, r := range prCtx.reviews {
		var fresh []*base.ReviewComment
		for _, c := range r.Comments {
			current[c.ID] = bitbucketCurrent{c.Content, c.Task}
			// the uploader can't place one without a diff or a merge base: left out, it adds no empty review
			if rows[c.ID] == nil && c.DiffHunk != "" && gpr.MergeBase != "" {
				fresh = append(fresh, c)
			}
		}
		if len(fresh) > 0 {
			copied := *r
			copied.Comments = fresh
			inline = append(inline, &copied)
		}
	}

	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.LocalID)
	}
	comments := map[int64]*issues_model.Comment{}
	tasks := map[int64]*issues_model.PullTask{}
	if err := db.GetEngine(x.ctx).In("id", ids).Find(&comments); err != nil {
		return 0, err
	}
	var taskList []*issues_model.PullTask
	if err := db.GetEngine(x.ctx).In("comment_id", ids).Find(&taskList); err != nil {
		return 0, err
	}
	for _, t := range taskList {
		tasks[t.CommentID] = t
	}
	taskState := func(id int64) string {
		switch t := tasks[id]; {
		case t == nil:
			return ""
		case t.IsDone:
			return base.TaskDone
		default:
			return base.TaskOpen
		}
	}

	n := 0
	for _, bitbucketID := range slices.Sorted(func(yield func(int64) bool) {
		for id := range rows {
			if !yield(id) {
				return
			}
		}
	}) {
		row := rows[bitbucketID]
		c, cur := comments[row.LocalID], current[bitbucketID]
		_, inBitbucket := current[bitbucketID]
		if c == nil { // deleted in gitdepo, or imported by an earlier version (recordBaseline)
			switch {
			case !inBitbucket && row.LocalID == 0:
				x.refuse(number, "comment %d, imported by an earlier version, was deleted in Bitbucket: kept in gitdepo", bitbucketID)
				fallthrough
			case !inBitbucket:
				if err := repo_model.DeleteBitbucketImported(x.ctx, row.ID); err != nil {
					return n, err
				}
			case bitbucketCommentDigest(cur.text, cur.task) == row.Source:
			case row.LocalID == 0:
				x.refuse(number, "comment %d, imported by an earlier version, was edited in Bitbucket: the edit not applied", bitbucketID)
			default:
				x.refuse(number, "comment %d was deleted in gitdepo: Bitbucket's edit not applied", bitbucketID)
			}
			continue
		}
		if c.Type == issues_model.CommentTypeComment { // a parent of new replies
			x.g.commentMap[commentKey{issue.ID, bitbucketID}] = migratedComment{
				id: c.ID, posterID: c.PosterID, originalAuthor: c.OriginalAuthor,
				firstLine: strings.TrimSuffix(strings.SplitN(c.Content[min(row.PrefixLen, len(c.Content)):], "\n", 2)[0], "\r"),
			}
		}
		localChanged := bitbucketCommentDigest(c.Content, taskState(c.ID)) != row.Local
		switch {
		case !inBitbucket && localChanged:
			x.refuse(number, "comment %d was deleted in Bitbucket but changed in gitdepo: kept", bitbucketID)
		case !inBitbucket:
			if err := db.WithTx(x.ctx, func(ctx context.Context) error {
				if err := lockUnchangedComment(ctx, c, tasks[c.ID]); err != nil {
					return err
				}
				if err := issues_model.DeleteComment(ctx, c); err != nil {
					return err
				}
				if _, err := db.GetEngine(ctx).Where("comment_id = ?", c.ID).Delete(new(issues_model.PullTask)); err != nil {
					return err
				}
				return repo_model.DeleteBitbucketImported(ctx, row.ID)
			}); errors.Is(err, errBitbucketChangedMeanwhile) {
				x.refuse(number, "comment %d was deleted in Bitbucket but changed in gitdepo meanwhile: kept", bitbucketID)
				continue
			} else if err != nil {
				return n, err
			}
			n++
		case bitbucketCommentDigest(cur.text, cur.task) == row.Source:
		case localChanged:
			x.refuse(number, "comment %d was changed in gitdepo: Bitbucket's edit not applied", bitbucketID)
		default:
			if err := x.updateComment(issue, row, c, tasks[c.ID], cur); errors.Is(err, errBitbucketChangedMeanwhile) {
				x.refuse(number, "comment %d was changed in gitdepo meanwhile: Bitbucket's edit not applied", bitbucketID)
				continue
			} else if err != nil {
				return n, err
			}
			n++
		}
	}

	if len(plain) > 0 {
		if err := x.g.CreateComments(plain...); err != nil {
			return n, err
		}
	}
	if len(inline) > 0 {
		if err := x.g.CreateReviews(inline...); err != nil {
			return n, err
		}
	}
	// the uploader drops inline comments it can't place: count what it recorded
	after, err := repo_model.FindBitbucketImported(x.ctx, issue.ID, repo_model.BitbucketImportedComment)
	if err != nil {
		return n, err
	}
	for id := range after {
		if rows[id] == nil {
			n++
		}
	}
	return n, nil
}

// updateComment replaces the text of a comment (keeping the quote of a reply) and its task state with Bitbucket's.
func (x *bitbucketDelta) updateComment(issue *issues_model.Issue, row *repo_model.BitbucketImported, c *issues_model.Comment, task *issues_model.PullTask, cur bitbucketCurrent) error {
	return db.WithTx(x.ctx, func(ctx context.Context) error {
		if err := lockUnchangedComment(ctx, c, task); err != nil {
			return err
		}
		c.Content = c.Content[:min(row.PrefixLen, len(c.Content))] + cur.text
		c.UpdatedUnix = timeutil.TimeStampNow()
		if _, err := db.GetEngine(ctx).ID(c.ID).Cols("content", "updated_unix").NoAutoTime().Update(c); err != nil {
			return err
		}
		switch {
		case cur.task == "" && task != nil:
			if _, err := db.GetEngine(ctx).ID(task.ID).Delete(new(issues_model.PullTask)); err != nil {
				return err
			}
		case cur.task != "" && task != nil:
			task.IsDone, task.Content = cur.task == base.TaskDone, util.TruncateRunes(cur.text, 255)
			if _, err := db.GetEngine(ctx).ID(task.ID).Cols("is_done", "content").Update(task); err != nil {
				return err
			}
		case cur.task != "":
			if err := db.Insert(ctx, pullTask(issue, c, cur.text, cur.task)); err != nil {
				return err
			}
		}
		row.Source, row.Local = bitbucketCommentDigest(cur.text, cur.task), bitbucketCommentDigest(c.Content, cur.task)
		return repo_model.SaveBitbucketImported(ctx, row)
	})
}

// lockUnchangedComment locks the comment and its task in the transaction, with a no-op UPDATE conditional on what the
// delta read (a plain read could see a snapshot), and returns errBitbucketChangedMeanwhile when either changed since.
func lockUnchangedComment(ctx context.Context, c *issues_model.Comment, task *issues_model.PullTask) error {
	n, err := db.GetEngine(ctx).Exec("UPDATE comment SET content = content WHERE id = ? AND content = ?", c.ID, c.Content)
	if err != nil {
		return err
	}
	if rows, err := n.RowsAffected(); err != nil {
		return err
	} else if rows != 1 {
		return errBitbucketChangedMeanwhile
	}
	if task == nil {
		has, err := db.GetEngine(ctx).Where("comment_id = ?", c.ID).Exist(new(issues_model.PullTask))
		if err == nil && has {
			err = errBitbucketChangedMeanwhile
		}
		return err
	}
	n, err = db.GetEngine(ctx).Exec("UPDATE pull_task SET is_done = is_done WHERE id = ? AND is_done = ?", task.ID, task.IsDone)
	if err != nil {
		return err
	}
	if rows, err := n.RowsAffected(); err != nil {
		return err
	} else if rows != 1 {
		return errBitbucketChangedMeanwhile
	}
	return nil
}

// updateReviewers applies the reviewer states that changed in Bitbucket, unless the reviewer reviewed in gitdepo since,
// and returns how many it changed.
func (x *bitbucketDelta) updateReviewers(issue *issues_model.Issue, raw bitbucketPullRequest) (int, error) {
	rows, err := repo_model.FindBitbucketImported(x.ctx, issue.ID, repo_model.BitbucketImportedReviewer)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range raw.Reviewers {
		state, row := bitbucketReviewerState(r.Status), rows[r.User.ID]
		if row == nil {
			row = &repo_model.BitbucketImported{RepoID: x.repo.ID, IssueID: issue.ID, Kind: repo_model.BitbucketImportedReviewer, BitbucketID: r.User.ID, Source: bitbucketUnapproved}
		}
		if state == row.Source {
			continue
		}
		reviewer := &base.Review{IssueIndex: issue.Index, ReviewerID: r.User.ID, ReviewerName: r.User.Name, CreatedAt: time.UnixMilli(raw.UpdatedDate), CommitID: r.LastReviewedCommit}
		who := issues_model.Review{}
		if err := x.g.remapUser(reviewer, &who); err != nil {
			return n, err
		}
		if has, err := reviewsOf(x.ctx, issue.ID, row.LocalID, &who).Exist(new(issues_model.Review)); err != nil {
			return n, err
		} else if has {
			x.refuse(issue.Index, "%s reviewed in gitdepo since: Bitbucket's review state %s not applied", util.StripControl(r.User.Name), state)
			continue
		}

		switch state {
		case bitbucketApproved:
			reviewer.State = base.ReviewStateApproved
		case bitbucketNeedsWork:
			reviewer.State = base.ReviewStateChangesRequested
		default:
			if row.LocalID != 0 {
				if _, err := db.GetEngine(x.ctx).ID(row.LocalID).In("type", issues_model.ReviewTypeApprove, issues_model.ReviewTypeReject).Cols("dismissed").Update(&issues_model.Review{Dismissed: true}); err != nil {
					return n, err
				}
			}
			if raw.State == "OPEN" {
				reviewer.State = base.ReviewStateRequestReview
			}
		}
		if reviewer.State != "" {
			if err := x.g.CreateReviews(reviewer); err != nil { // records the reviewer's state
				return n, err
			}
		} else {
			row.Source = state
			if err := repo_model.SaveBitbucketImported(x.ctx, row); err != nil {
				return n, err
			}
		}
		n++
	}
	return n, nil
}
