// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"context"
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
	"forgejo.org/modules/setting"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	"forgejo.org/services/pull"
)

// BitbucketUpdated is the status of the pull requests of a repository imported before that a later run updated.
const BitbucketUpdated = "updated"

// bitbucketDeltaRef is where a delta run fetches the pull request heads to, for as long as it runs.
const bitbucketDeltaRef = "refs/bitbucket-delta/"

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
	conflict map[int64][]string
}

func (x *bitbucketDelta) refuse(number int64, format string, args ...any) {
	x.conflict[number] = append(x.conflict[number], fmt.Sprintf(format, args...))
}

// importBitbucketDelta reads again the pull requests of an imported repository that changed in Bitbucket since the
// last run (by updatedDate, from the origin's cursor) and updates them in place, keyed by their Bitbucket IDs: title,
// description, state, head, comments, tasks and reviewer states, and imports the new ones. A change that meets one
// made in gitdepo since is not applied and is reported, with the pull request as partial. It writes nothing when no
// pull request changed.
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
	// the same millisecond again: a pull request changed right after the last run read it is read once more
	changed := slices.DeleteFunc(listed, func(pr bitbucketPullRequest) bool { return pr.UpdatedDate < origin.PullUpdated })
	if len(changed) == 0 {
		return nil
	}
	slices.SortStableFunc(changed, func(a, b bitbucketPullRequest) int {
		if a.UpdatedDate != b.UpdatedDate {
			return int(a.UpdatedDate - b.UpdatedDate)
		}
		return int(a.ID - b.ID)
	})

	ctx, release, err := repo_module.LockWrite(withBitbucketRecord(ctx), repo)
	if err != nil {
		return err
	}
	defer release()
	if err := fetchBitbucketPullHeads(ctx, repo, ritem.OldHTTP, token); err != nil {
		return err
	}
	defer func() {
		if err := dropBitbucketDeltaRefs(context.WithoutCancel(ctx), repo); err != nil {
			report.Items = append(report.Items, &BitbucketImportItem{Kind: "pull_requests", Bitbucket: ritem.Bitbucket, Name: ritem.Name, Status: BitbucketFailed, Reason: "removing the fetched heads under " + bitbucketDeltaRef + " failed: " + err.Error()})
		}
	}()

	g := NewGiteaLocalUploader(ctx, doer, repo.OwnerName, repo.Name)
	g.gitServiceType = structs.BitbucketDataCenterService
	if err := g.openRepo(repo); err != nil {
		return err
	}
	defer g.Close()
	g.EnableCommentReplyTo()
	x := &bitbucketDelta{ctx: ctx, doer: doer, repo: repo, g: g, conflict: map[int64][]string{}}
	pulls, err := repo_model.GetBitbucketImportedPulls(ctx, repo.ID)
	if err != nil {
		return err
	}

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
		addBitbucketDeltaReport(report, ritem, x)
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
		// the cursor moves past each pull request done: a failure later reads it no more
		if err := repo_model.SetBitbucketPullUpdated(context.WithoutCancel(ctx), repo.ID, raw.UpdatedDate); err != nil {
			return err
		}
	}
	return nil
}

func addBitbucketDeltaReport(report *BitbucketImportReport, ritem *BitbucketImportItem, x *bitbucketDelta) {
	if x.updated+x.created > 0 {
		report.Items = append(report.Items, &BitbucketImportItem{
			Kind: "pull_requests", Bitbucket: ritem.Bitbucket, Name: ritem.Name, Status: BitbucketUpdated,
			Reason: fmt.Sprintf("%d updated, %d new", x.updated, x.created),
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
	if err := dropBitbucketDeltaRefs(ctx, repo); err != nil { // of a run that died
		return err
	}
	header := ""
	if token != "" {
		header = "Bearer " + token
	}
	env, err := git.AuthorizationEnv(cloneURL, header)
	if err != nil {
		return err
	}
	cmd := git.NewCommand(ctx, "-c", "http.followRedirects=false")
	if setting.Migrations.SkipTLSVerify {
		cmd.AddArguments("-c", "http.sslVerify=false")
	}
	_, stderr, err := cmd.AddArguments("fetch", "--no-tags", "--quiet").
		AddDashesAndList(cloneURL, "+"+git.PullRequestsPrefix+"*/from:"+bitbucketDeltaRef+"*").
		RunStdString(&git.RunOpts{Dir: repo.RepoPath(), Env: env, Timeout: 30 * time.Minute})
	if err != nil {
		return fmt.Errorf("fetching the pull request heads: %w: %s", err, util.SanitizeCredentialURLs(stderr))
	}
	return nil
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
	if has, err := db.GetEngine(x.ctx).Where("repo_id = ? AND `index` = ?", x.repo.ID, pr.Number).Exist(new(issues_model.Issue)); err != nil {
		return err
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

// setDeltaHead makes the pull request's head the fetched one when Bitbucket still has it: the head commit of an open
// pull request is there.
func (x *bitbucketDelta) setDeltaHead(pr *base.PullRequest) error {
	if fetched, err := gitRefCommit(x.ctx, x.repo, fmt.Sprintf("%s%d", bitbucketDeltaRef, pr.Number)); err == nil && fetched != pr.Head.SHA {
		return fmt.Errorf("the fetched head %s isn't the listed one %s; run the import again", fetched, pr.Head.SHA)
	}
	return nil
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
	n, err := x.updateComments(issue, pr.Number, prCtx)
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

// updateFields applies Bitbucket's title, description, state and head when they changed there and not in gitdepo.
func (x *bitbucketDelta) updateFields(row *repo_model.BitbucketImported, issue *issues_model.Issue, gpr *issues_model.PullRequest, pr *base.PullRequest, raw bitbucketPullRequest) (bool, error) {
	source := bitbucketPullSource(raw)
	if source == row.Source {
		return false, nil
	}
	head, _ := gitRefCommit(x.ctx, x.repo, gpr.GetGitRefName())
	if bitbucketPullLocal(issue, gpr, head) != row.Local {
		x.refuse(pr.Number, "the title, description, state or head changed in gitdepo: Bitbucket's changes to them not applied")
		return false, nil
	}
	if gpr.HasMerged && !pr.Merged {
		x.refuse(pr.Number, "merged in gitdepo, but no longer merged in Bitbucket: not changed")
		return false, nil
	}

	if pr.Head.SHA != "" && pr.Head.SHA != head {
		if err := x.setDeltaHead(pr); err != nil {
			return false, err
		}
		if _, err := gitRefCommit(x.ctx, x.repo, pr.Head.SHA); err == nil {
			if _, _, err := git.NewCommand(x.ctx, "update-ref", "--no-deref").AddDynamicArguments(gpr.GetGitRefName(), pr.Head.SHA).RunStdString(&git.RunOpts{Dir: x.repo.RepoPath()}); err != nil {
				return false, err
			}
			head = pr.Head.SHA
		} else {
			x.refuse(pr.Number, "the new head commit isn't in Bitbucket's pull request refs any more: the head is kept")
		}
	}
	issue.Title = migratedPullTitle(pr.Title, pr.IsDraft)
	issue.Content = pr.Content
	issue.IsClosed = pr.State == "closed"
	issue.ClosedUnix = 0
	if pr.Closed != nil {
		issue.ClosedUnix = timeutil.TimeStamp(pr.Closed.Unix())
	}
	issue.UpdatedUnix = timeutil.TimeStamp(pr.Updated.Unix())
	err := db.WithTx(x.ctx, func(ctx context.Context) error {
		if _, err := db.GetEngine(ctx).ID(issue.ID).Cols("name", "content", "is_closed", "closed_unix", "updated_unix").NoAutoTime().Update(issue); err != nil {
			return err
		}
		if pr.Merged && !gpr.HasMerged {
			gpr.HasMerged, gpr.MergedCommitID, gpr.MergerID = true, pr.MergeCommitSHA, x.doer.ID
			if pr.MergedTime != nil {
				gpr.MergedUnix = timeutil.TimeStamp(pr.MergedTime.Unix())
			}
			if _, err := db.GetEngine(ctx).ID(gpr.ID).Cols("has_merged", "merged_commit_id", "merger_id", "merged_unix").NoAutoTime().Update(gpr); err != nil {
				return err
			}
		}
		row.Source, row.Local = source, bitbucketPullLocal(issue, gpr, head)
		return repo_model.SaveBitbucketImported(ctx, row)
	})
	if err != nil {
		return false, err
	}
	issue_indexer.UpdateIssueIndexer(x.ctx, issue.ID)
	if !gpr.HasMerged {
		pull.AddToTaskQueue(x.ctx, gpr)
	}
	return true, nil
}

// bitbucketCurrent is a comment as Bitbucket has it now.
type bitbucketCurrent struct {
	text, task string
}

// updateComments applies the comments changed, deleted and added in Bitbucket, and returns how many it changed.
func (x *bitbucketDelta) updateComments(issue *issues_model.Issue, number int64, prCtx *bitbucketPRContext) (int, error) {
	rows, err := repo_model.FindBitbucketImported(x.ctx, issue.ID, repo_model.BitbucketImportedComment)
	if err != nil {
		return 0, err
	}
	current := map[int64]bitbucketCurrent{}
	var plain []*base.Comment
	for _, c := range prCtx.comments {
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
			if rows[c.ID] == nil {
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
		if c == nil { // deleted in gitdepo
			if !inBitbucket {
				if err := repo_model.DeleteBitbucketImported(x.ctx, row.ID); err != nil {
					return n, err
				}
			} else if bitbucketCommentDigest(cur.text, cur.task) != row.Source {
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
				if err := issues_model.DeleteComment(ctx, c); err != nil {
					return err
				}
				if _, err := db.GetEngine(ctx).Where("comment_id = ?", c.ID).Delete(new(issues_model.PullTask)); err != nil {
					return err
				}
				return repo_model.DeleteBitbucketImported(ctx, row.ID)
			}); err != nil {
				return n, err
			}
			n++
		case bitbucketCommentDigest(cur.text, cur.task) == row.Source:
		case localChanged:
			x.refuse(number, "comment %d was changed in gitdepo: Bitbucket's edit not applied", bitbucketID)
		default:
			if err := x.updateComment(issue, row, c, tasks[c.ID], cur); err != nil {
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
		local := db.GetEngine(x.ctx).Where("issue_id = ? AND id > ?", issue.ID, row.LocalID).
			In("type", issues_model.ReviewTypeApprove, issues_model.ReviewTypeReject, issues_model.ReviewTypeRequest)
		if who.ReviewerID != 0 {
			local.And("reviewer_id = ?", who.ReviewerID)
		} else {
			local.And("original_author_id = ?", who.OriginalAuthorID)
		}
		if has, err := local.Exist(new(issues_model.Review)); err != nil {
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
