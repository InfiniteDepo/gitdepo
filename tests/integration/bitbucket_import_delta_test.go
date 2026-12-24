// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	activities_model "forgejo.org/models/activities"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	gitmodule "forgejo.org/modules/git"
	"forgejo.org/modules/json"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/util"
	"forgejo.org/services/migrations"
	"forgejo.org/services/migrations/allowlist"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"xorm.io/builder"
)

// bitbucketDeltaComment is a comment of the delta mock; replies are nested as in Bitbucket.
type bitbucketDeltaComment struct {
	ID       int64                    `json:"id"`
	Text     string                   `json:"text"`
	Author   map[string]any           `json:"author"`
	Created  int64                    `json:"createdDate"`
	Updated  int64                    `json:"updatedDate"`
	Severity string                   `json:"severity,omitempty"`
	State    string                   `json:"state,omitempty"`
	Comments []*bitbucketDeltaComment `json:"comments"`
}

// bitbucketDeltaPull is a pull request of the delta mock, changed between runs.
type bitbucketDeltaPull struct {
	ID        int64
	Title     string
	Body      string
	State     string
	Head      string
	Merge     string // the merge commit of a merged pull request
	Reopened  bool   // declined, then reopened
	Updated   int64
	Reviewers []map[string]any
	Comments  []*bitbucketDeltaComment
}

func bitbucketDeltaUser(id int, name string) map[string]any {
	return map[string]any{"id": id, "name": name, "emailAddress": name + "@example.com"}
}

// bitbucketDeltaServer is what the mock serves of DLT/svc, as it holds it at each request.
type bitbucketDeltaServer struct {
	mu     sync.Mutex
	pulls  map[int64]*bitbucketDeltaPull
	clock  int64           // the server's time (Unix seconds), sent as the Date of the pull request answers
	onPage func(start int) // called, under mu, before a page of the pull request list is served
}

// serveBitbucketDeltaPulls makes the mock serve the pull requests of DLT/svc, one per page.
func serveBitbucketDeltaPulls(m *bitbucketMock, srv *bitbucketDeltaServer, master string) {
	mu, pulls := &srv.mu, srv.pulls
	m.restHook.Store(new(func(w http.ResponseWriter, r *http.Request, rest []string) bool {
		if len(rest) < 5 || !strings.EqualFold(rest[1], "DLT") || rest[4] != "pull-requests" {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Date", time.Unix(srv.clock, 0).UTC().Format(http.TimeFormat))
		ref := func(branch, commit string) map[string]any {
			return map[string]any{"displayId": branch, "latestCommit": commit, "repository": map[string]any{"slug": "svc", "project": map[string]string{"key": "DLT"}}}
		}
		if len(rest) == 5 {
			start, _ := strconv.Atoi(r.URL.Query().Get("start"))
			if srv.onPage != nil {
				srv.onPage(start)
			}
			ids := make([]int64, 0, len(pulls))
			for id := range pulls {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			values := []map[string]any{}
			for _, id := range ids {
				p := pulls[id]
				v := map[string]any{
					"id": p.ID, "title": p.Title, "description": p.Body, "state": p.State,
					"createdDate": 1700000000000 + p.ID*1000, "updatedDate": p.Updated,
					"author": map[string]any{"user": bitbucketDeltaUser(9, "alice")}, "fromRef": ref("branch2", p.Head), "toRef": ref("master", master),
					"reviewers": p.Reviewers,
				}
				if p.State != "OPEN" {
					v["closedDate"] = p.Updated
				}
				if p.Merge != "" {
					v["properties"] = map[string]any{"mergeCommit": map[string]any{"id": p.Merge}}
				}
				values = append(values, v)
			}
			page := map[string]any{"isLastPage": start+1 >= len(values), "values": values[min(start, len(values)):min(start+1, len(values))]}
			if start+1 < len(values) {
				page["nextPageStart"] = start + 1
			}
			_ = json.NewEncoder(w).Encode(page)
			return true
		}
		if len(rest) == 7 && rest[6] == "activities" {
			id, _ := strconv.ParseInt(rest[5], 10, 64)
			values := []map[string]any{}
			if p := pulls[id]; p.State == "MERGED" || p.State == "DECLINED" { // the newest activity
				values = append(values, map[string]any{"id": id*1000 + 1, "action": p.State, "createdDate": p.Updated, "user": bitbucketDeltaUser(9, "alice")})
			} else if p.Reopened {
				values = append(values,
					map[string]any{"id": id*1000 + 3, "action": "REOPENED", "createdDate": p.Updated, "user": bitbucketDeltaUser(7, "bob")},
					map[string]any{"id": id*1000 + 2, "action": "DECLINED", "createdDate": p.Updated - 1, "user": bitbucketDeltaUser(7, "bob")})
			}
			for _, c := range slices.Backward(pulls[id].Comments) { // newest first
				values = append(values, map[string]any{"id": c.ID * 100, "action": "COMMENTED", "commentAction": "ADDED", "createdDate": c.Created, "user": c.Author, "comment": c})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"isLastPage": true, "values": values})
			return true
		}
		return false
	}))
}

func TestBitbucketImportDelta(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) })()
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowUnencrypted, true, func() { require.NoError(t, allowlist.Init()) })()
		ctx := t.Context()
		server := newBitbucketMock(t, map[string]string{"DLT": "Delta"}, map[string][]string{"DLT": {"svc"}})
		defer server.Close()
		// the test's own commits name their author: CI's git has no identity of its own
		identity := append(os.Environ(), "GIT_AUTHOR_NAME=Bitbucket", "GIT_AUTHOR_EMAIL=bb@example.com", "GIT_COMMITTER_NAME=Bitbucket", "GIT_COMMITTER_EMAIL=bb@example.com")
		gitIn := func(dir string, args ...string) ([]byte, error) {
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			cmd.Env = identity
			return cmd.CombinedOutput()
		}
		git := func(args ...string) string {
			out, err := gitIn(server.bare, args...)
			require.NoError(t, err, string(out))
			return strings.TrimSpace(string(out))
		}
		master, branch2 := git("rev-parse", "master"), git("rev-parse", "branch2")
		// Bitbucket keeps the heads of the open pull requests
		git("update-ref", "refs/pull-requests/1/from", branch2)
		git("update-ref", "refs/pull-requests/2/from", branch2)
		git("update-server-info")

		alice, bob := bitbucketDeltaUser(9, "alice"), bitbucketDeltaUser(7, "bob")
		comment := func(id int64, text string, author map[string]any, replies ...*bitbucketDeltaComment) *bitbucketDeltaComment {
			return &bitbucketDeltaComment{ID: id, Text: text, Author: author, Created: 1700000100000 + id, Updated: 1700000100000 + id, Comments: replies}
		}
		task := comment(12, "Fix the build", bob)
		task.Severity, task.State = "BLOCKER", "OPEN"
		srv := &bitbucketDeltaServer{clock: 1700000260}
		mu := &srv.mu
		srv.pulls = map[int64]*bitbucketDeltaPull{
			1: {
				ID: 1, Title: "One", Body: "Body", State: "OPEN", Head: branch2, Updated: 1700000200000,
				Reviewers: []map[string]any{{"user": bob, "status": "UNAPPROVED"}},
				Comments:  []*bitbucketDeltaComment{comment(10, "Comment", alice, comment(11, "Reply", bob)), task},
			},
			2: {ID: 2, Title: "Two", Body: "Body", State: "OPEN", Head: branch2, Updated: 1700000200001, Comments: []*bitbucketDeltaComment{comment(20, "Twenty", alice)}},
			3: {ID: 3, Title: "Three", Body: "Body", State: "MERGED", Head: branch2, Updated: 1700000150000, Comments: []*bitbucketDeltaComment{comment(30, "Thirty", alice)}},
		}
		pulls := srv.pulls
		serveBitbucketDeltaPulls(server, srv, master)
		opts := migrations.BitbucketImportOptions{Server: server.URL, Token: bitbucketTestToken, Projects: []string{"DLT"}, PullRequests: true}
		items := func(report *migrations.BitbucketImportReport) map[string]string {
			s := map[string]string{}
			for _, item := range report.Items {
				s[item.Kind+" "+item.Bitbucket] = item.Status + ": " + item.Reason
			}
			return s
		}

		report, err := migrations.ImportBitbucket(ctx, "user1", "org3", opts)
		require.NoError(t, err)
		require.Equal(t, migrations.BitbucketCreated+": ", items(report)["repository DLT/svc"])
		svc, err := repo_model.GetRepositoryByPath(db.DefaultContext, 3, "delta", "svc")
		require.NoError(t, err)
		origin := unittest.AssertExistsAndLoadBean(t, &repo_model.BitbucketOrigin{RepoID: svc.ID})
		assert.EqualValues(t, 1700000200000, origin.PullUpdated, "the cursor is the server's time of the listing, less a minute")
		assert.Equal(t, 3, unittest.GetCount(t, &repo_model.BitbucketImported{RepoID: svc.ID, Kind: repo_model.BitbucketImportedPull}))
		assert.Equal(t, 6, unittest.GetCount(t, &repo_model.BitbucketImported{RepoID: svc.ID, Kind: repo_model.BitbucketImportedComment}), "5 comments and the merge of #3")

		pull := func(index int64) (*issues_model.Issue, *issues_model.PullRequest) {
			issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{RepoID: svc.ID, Index: index})
			return issue, unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{IssueID: issue.ID})
		}
		texts := func(index int64) []string {
			issue, _ := pull(index)
			var comments []*issues_model.Comment
			require.NoError(t, db.GetEngine(db.DefaultContext).Where("issue_id = ? AND type = ?", issue.ID, issues_model.CommentTypeComment).OrderBy("id").Find(&comments))
			var out []string
			for _, c := range comments {
				out = append(out, commentLink.ReplaceAllString(c.Content, "<link>"))
			}
			return out
		}
		require.Equal(t, []string{"Comment", "@alice wrote in <link>:\n> Comment\n\nReply", "Fix the build"}, texts(1))
		events := func(index int64) []issues_model.CommentType {
			issue, _ := pull(index)
			var comments []*issues_model.Comment
			require.NoError(t, db.GetEngine(db.DefaultContext).Where("issue_id = ?", issue.ID).
				In("type", issues_model.CommentTypeMergePull, issues_model.CommentTypeClose, issues_model.CommentTypeReopen).OrderBy("id").Find(&comments))
			var out []issues_model.CommentType
			for _, c := range comments {
				out = append(out, c.Type)
			}
			return out
		}
		assert.Equal(t, []issues_model.CommentType{issues_model.CommentTypeMergePull}, events(3), "the merge is on the timeline")

		t.Run("a run with nothing changed in Bitbucket writes nothing", func(t *testing.T) {
			before := countBitbucketImportRows(t)
			report, err := migrations.ImportBitbucket(ctx, "user1", "org3", opts)
			require.NoError(t, err)
			for _, item := range report.Items {
				assert.Equal(t, migrations.BitbucketReused, item.Status, item.Kind+" "+item.Bitbucket)
			}
			assert.Equal(t, before, countBitbucketImportRows(t))
		})

		t.Run("a later run updates in place and keeps what changed in gitdepo", func(t *testing.T) {
			// gitdepo: the title of #2 and comment 20 are edited
			issue2, _ := pull(2)
			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE issue SET name = 'Two (gitdepo)' WHERE id = ?", issue2.ID)
			require.NoError(t, err)
			_, err = db.GetEngine(db.DefaultContext).Exec("UPDATE comment SET content = 'Twenty (gitdepo)' WHERE issue_id = ? AND content = 'Twenty'", issue2.ID)
			require.NoError(t, err)

			// Bitbucket: #1 edited, its head moved, a reply deleted, a comment added, the task resolved, bob approved;
			// #2 declined and its comment edited; #4 is new
			mu.Lock()
			p1 := pulls[1]
			p1.Title, p1.Body, p1.Head, p1.Updated = "One v2", "Body v2", master, 1700000300000
			p1.Reviewers = []map[string]any{{"user": bob, "status": "APPROVED", "lastReviewedCommit": master}}
			p1.Comments[0].Text, p1.Comments[0].Updated, p1.Comments[0].Comments = "Comment v2", 1700000300000, nil
			p1.Comments[1].State = "RESOLVED"
			p1.Comments = append(p1.Comments, comment(13, "New", alice))
			pulls[2].State, pulls[2].Updated, pulls[2].Comments[0].Text = "DECLINED", 1700000300001, "Twenty v2"
			pulls[4] = &bitbucketDeltaPull{ID: 4, Title: "Four", Body: "Body", State: "OPEN", Head: branch2, Updated: 1700000300002, Comments: []*bitbucketDeltaComment{comment(40, "Forty", bob)}}
			srv.clock = 1700000360
			mu.Unlock()
			git("update-ref", "refs/pull-requests/1/from", master)
			git("update-ref", "refs/pull-requests/4/from", branch2)
			git("update-ref", "-d", "refs/pull-requests/2/from")
			git("update-server-info")

			report, err := migrations.ImportBitbucket(ctx, "user1", "org3", opts)
			require.NoError(t, err)
			got := items(report)
			assert.Equal(t, migrations.BitbucketReused+": ", got["repository DLT/svc"])
			assert.Equal(t, migrations.BitbucketUpdated+": 1 updated, 1 new", got["pull_requests DLT/svc"])
			assert.Equal(t, migrations.BitbucketPartial+": the title, description, state or head changed in gitdepo: Bitbucket's changes to them not applied; "+
				"comment 20 was changed in gitdepo: Bitbucket's edit not applied", got["pull_request DLT/svc #2"])
			assert.NotContains(t, got, "pull_request DLT/svc #1")

			issue1, pr1 := pull(1)
			assert.Equal(t, "One v2", issue1.Title)
			assert.Equal(t, "Body v2", issue1.Content)
			assert.False(t, issue1.IsClosed)
			gitdepoHead, err := exec.Command("git", "-C", svc.RepoPath(), "rev-parse", pr1.GetGitRefName()).Output()
			require.NoError(t, err)
			assert.Equal(t, master, strings.TrimSpace(string(gitdepoHead)), "the head moved")
			assert.Equal(t, []string{"Comment v2", "Fix the build", "New"}, texts(1), "edited, reply deleted, one new comment")
			unittest.AssertExistsAndLoadBean(t, &issues_model.PullTask{IssueID: issue1.ID, Content: "Fix the build", IsDone: true})
			approval := unittest.AssertExistsAndLoadBean(t, &issues_model.Review{IssueID: issue1.ID, Type: issues_model.ReviewTypeApprove, OriginalAuthor: "bob"})
			assert.Equal(t, master, approval.CommitID, "the reviewed commit is kept")

			issue2, _ = pull(2)
			assert.Equal(t, "Two (gitdepo)", issue2.Title)
			assert.False(t, issue2.IsClosed, "the state isn't applied over a local change")
			assert.Empty(t, events(2), "nor its decline entry")
			assert.Equal(t, []string{"Twenty (gitdepo)"}, texts(2))

			issue4, _ := pull(4)
			assert.Equal(t, "Four", issue4.Title)
			assert.Equal(t, []string{"Forty"}, texts(4))
			assert.EqualValues(t, 1700000300000, unittest.AssertExistsAndLoadBean(t, &repo_model.BitbucketOrigin{RepoID: svc.ID}).PullUpdated)

			refs, err := exec.Command("git", "-C", svc.RepoPath(), "for-each-ref", "refs/bitbucket-delta/").Output()
			require.NoError(t, err)
			assert.Empty(t, strings.TrimSpace(string(refs)), "the fetched heads are dropped")
		})

		t.Run("running it again duplicates nothing", func(t *testing.T) {
			before := countBitbucketImportRows(t)
			report, err := migrations.ImportBitbucket(ctx, "user1", "org3", opts)
			require.NoError(t, err)
			assert.NotContains(t, items(report), "pull_requests DLT/svc")
			assert.Equal(t, before, countBitbucketImportRows(t))
		})

		t.Run("a merge in Bitbucket is applied", func(t *testing.T) {
			mu.Lock()
			pulls[1].State, pulls[1].Updated = "MERGED", 1700000400000
			srv.clock = 1700000460
			mu.Unlock()
			report, err := migrations.ImportBitbucket(ctx, "user1", "org3", opts)
			require.NoError(t, err)
			assert.Equal(t, migrations.BitbucketUpdated+": 1 updated, 0 new", items(report)["pull_requests DLT/svc"])
			issue1, pr1 := pull(1)
			assert.True(t, issue1.IsClosed)
			assert.True(t, pr1.HasMerged)
			assert.EqualValues(t, 1700000400, pr1.MergedUnix)
			assert.Equal(t, []issues_model.CommentType{issues_model.CommentTypeMergePull}, events(1))
		})

		run := func(t *testing.T, clock int64) map[string]string {
			t.Helper()
			mu.Lock()
			srv.clock = clock
			mu.Unlock()
			report, err := migrations.ImportBitbucket(ctx, "user1", "org3", opts)
			require.NoError(t, err)
			return items(report)
		}
		title := func(index int64) string {
			issue, _ := pull(index)
			return issue.Title
		}

		t.Run("a pull request changed while a run reads the list is read again", func(t *testing.T) {
			mu.Lock()
			pulls[3].Title, pulls[3].Updated = "Three v2", 1700000500000
			srv.onPage = func(start int) {
				if start == 3 { // #3 is read, #4 not yet: both change in Bitbucket, #3 first
					pulls[3].Title, pulls[3].Updated = "Three v3", 1700000561000
					pulls[4].Title, pulls[4].Updated = "Four v2", 1700000562000
				}
			}
			mu.Unlock()
			assert.Equal(t, migrations.BitbucketUpdated+": 2 updated, 0 new", run(t, 1700000560)["pull_requests DLT/svc"])
			assert.Equal(t, "Three v2", title(3), "as listed")
			assert.Equal(t, "Four v2", title(4))
			assert.EqualValues(t, 1700000500000, unittest.AssertExistsAndLoadBean(t, &repo_model.BitbucketOrigin{RepoID: svc.ID}).PullUpdated,
				"the cursor never passes the listing's start")

			mu.Lock()
			srv.onPage = nil
			mu.Unlock()
			assert.Equal(t, migrations.BitbucketUpdated+": 1 updated, 0 new", run(t, 1700000660)["pull_requests DLT/svc"])
			assert.Equal(t, "Three v3", title(3), "the change made during the earlier run")
		})

		t.Run("a pull request imported by an earlier version is taken as it is", func(t *testing.T) {
			issue4, _ := pull(4)
			_, err := db.GetEngine(db.DefaultContext).Where("issue_id = ?", issue4.ID).Delete(new(repo_model.BitbucketImported))
			require.NoError(t, err)
			mu.Lock()
			pulls[4].Title, pulls[4].Updated = "Four v3", 1700000700000
			mu.Unlock()
			got := run(t, 1700000760)
			assert.Equal(t, migrations.BitbucketUpdated+": 0 updated, 0 new, 1 imported by an earlier version taken as they are: later changes in Bitbucket update them", got["pull_requests DLT/svc"])
			assert.NotContains(t, got, "pull_request DLT/svc #4")
			assert.Equal(t, "Four v2", title(4), "nothing changed")

			mu.Lock()
			pulls[4].Title, pulls[4].Updated = "Four v4", 1700000800000
			pulls[4].Comments[0].Text = "Forty v2"
			pulls[4].Comments = append(pulls[4].Comments, comment(41, "Forty-one", alice))
			mu.Unlock()
			got = run(t, 1700000860)
			assert.Equal(t, migrations.BitbucketUpdated+": 1 updated, 0 new", got["pull_requests DLT/svc"])
			assert.Equal(t, migrations.BitbucketPartial+": comment 40, imported by an earlier version, was edited in Bitbucket: the edit not applied", got["pull_request DLT/svc #4"])
			assert.Equal(t, "Four v4", title(4))
			assert.Equal(t, []string{"Forty", "Forty-one"}, texts(4), "only the new comment is added")
		})

		t.Run("a pull request deleted in Bitbucket is reported once", func(t *testing.T) {
			mu.Lock()
			delete(pulls, 3)
			mu.Unlock()
			got := run(t, 1700000960)
			assert.Equal(t, migrations.BitbucketPartial+": deleted in Bitbucket: kept in gitdepo", got["pull_request DLT/svc #3"])
			assert.Equal(t, "Three v3", title(3))
			// a head left by a run that died is dropped, also by a run with nothing to read
			out, err := exec.Command("git", "-C", svc.RepoPath(), "update-ref", "refs/bitbucket-delta/9", master).CombinedOutput()
			require.NoError(t, err, string(out))
			assert.NotContains(t, run(t, 1700001060), "pull_request DLT/svc #3")
			refs, err := exec.Command("git", "-C", svc.RepoPath(), "for-each-ref", "refs/bitbucket-delta/").Output()
			require.NoError(t, err)
			assert.Empty(t, strings.TrimSpace(string(refs)))
		})

		t.Run("branches and tags follow Bitbucket and nothing of gitdepo's is lost", func(t *testing.T) {
			local := func(ref string) string {
				out, err := exec.Command("git", "-C", svc.RepoPath(), "rev-parse", "--verify", "--quiet", ref).Output()
				if err != nil {
					return ""
				}
				return strings.TrimSpace(string(out))
			}
			// Bitbucket: #4 is merged into master with a merge commit; a release branch, a topic branch and a tag are new
			merge := git("commit-tree", master+"^{tree}", "-p", master, "-p", branch2, "-m", "Merge pull request #4")
			git("update-ref", "refs/heads/master", merge)
			git("update-ref", "refs/heads/release", master)
			git("update-ref", "refs/heads/topic", branch2)
			git("tag", "v1", master)
			git("update-server-info")
			mu.Lock()
			pulls[4].State, pulls[4].Merge, pulls[4].Updated = "MERGED", merge, 1700001100000
			mu.Unlock()
			got := run(t, 1700001160)
			assert.Equal(t, migrations.BitbucketUpdated+": 1 branches updated, 2 new branches, 1 new tags", got["refs DLT/svc"])
			assert.Equal(t, migrations.BitbucketUpdated+": 1 updated, 0 new", got["pull_requests DLT/svc"])
			assert.Equal(t, merge, local("refs/heads/master"), "fast-forwarded")
			assert.Equal(t, master, local("refs/heads/release"))
			assert.Equal(t, master, local("refs/tags/v1^{commit}"))
			_, pr4 := pull(4)
			assert.True(t, pr4.HasMerged)
			assert.Equal(t, merge, pr4.MergedCommitID)
			assert.Equal(t, merge, local(pr4.MergedCommitID+"^{commit}"), "the merge commit is in gitdepo")
			unittest.AssertExistsAndLoadBean(t, &git_model.Branch{RepoID: svc.ID, Name: "topic"})
			unittest.AssertExistsAndLoadBean(t, &repo_model.Release{RepoID: svc.ID, TagName: "v1"})

			// gitdepo protects release; Bitbucket rewrites release and topic, moves v1 and deletes branch2
			require.NoError(t, db.Insert(db.DefaultContext, &git_model.ProtectedBranch{RepoID: svc.ID, RuleName: "release"}))
			rewritten := git("commit-tree", master+"^{tree}", "-m", "Rewritten")
			git("update-ref", "refs/heads/release", rewritten)
			git("update-ref", "refs/heads/topic", rewritten)
			git("tag", "-f", "v1", merge)
			git("update-ref", "-d", "refs/heads/branch2")
			git("update-server-info")
			got = run(t, 1700001260)
			assert.Equal(t, migrations.BitbucketUpdated+": 1 branches updated, 0 new branches, 0 new tags; rewritten in Bitbucket and followed: topic", got["refs DLT/svc"])
			assert.Equal(t, migrations.BitbucketPartial+": the protected branch doesn't fast-forward to Bitbucket's tip: gitdepo's kept", got["branch DLT/svc release"])
			assert.Equal(t, migrations.BitbucketPartial+": the tag points to another commit in Bitbucket: gitdepo's kept", got["tag DLT/svc v1"])
			assert.Equal(t, migrations.BitbucketPartial+": deleted in Bitbucket: kept in gitdepo", got["branch DLT/svc branch2"])
			assert.Equal(t, master, local("refs/heads/release"), "never moved backwards")
			assert.Equal(t, rewritten, local("refs/heads/topic"))
			assert.Equal(t, master, local("refs/tags/v1^{commit}"))
			assert.Equal(t, branch2, local("refs/heads/branch2"))

			// nothing new: what is kept was reported once, and a branch created in gitdepo is no Bitbucket branch
			svcGit := func(args ...string) string {
				out, err := gitIn(svc.RepoPath(), args...)
				require.NoError(t, err, string(out))
				return strings.TrimSpace(string(out))
			}
			svcGit("update-ref", "refs/heads/local-only", master)
			got = run(t, 1700001360)
			for _, key := range []string{"refs DLT/svc", "branch DLT/svc release", "tag DLT/svc v1", "branch DLT/svc branch2", "branch DLT/svc local-only"} {
				assert.NotContains(t, got, key)
			}

			// both sides moved: gitdepo has a commit on topic that Bitbucket's rewrite doesn't contain
			mine := svcGit("commit-tree", rewritten+"^{tree}", "-p", rewritten, "-m", "Only in gitdepo")
			svcGit("update-ref", "refs/heads/topic", mine, rewritten)
			again := git("commit-tree", master+"^{tree}", "-m", "Rewritten again")
			git("update-ref", "refs/heads/topic", again)
			git("update-server-info")
			got = run(t, 1700001460)
			assert.Equal(t, migrations.BitbucketPartial+": moved in gitdepo and rewritten in Bitbucket: gitdepo's kept", got["branch DLT/svc topic"])
			assert.Equal(t, mine, local("refs/heads/topic"), "gitdepo's commit is never dropped")
			assert.NotContains(t, run(t, 1700001470), "branch DLT/svc topic", "reported once")

			// listings counts the git requests of a run that reach Bitbucket: one for ls-remote, more for a fetch
			listings := 0
			counter := func(w http.ResponseWriter, r *http.Request, slug string) bool {
				if strings.HasSuffix(r.URL.Path, "/info/refs") {
					listings++
				}
				return false
			}
			server.gitHook.Store(&counter)
			// gitdepo is ahead on master: recorded once, then a run with nothing changed only lists the refs
			ahead := svcGit("commit-tree", merge+"^{tree}", "-p", merge, "-m", "Ahead in gitdepo")
			svcGit("update-ref", "refs/heads/master", ahead, merge)
			got = run(t, 1700001480)
			assert.NotContains(t, got, "branch DLT/svc master", "gitdepo ahead is nothing to report")
			assert.Equal(t, ahead, local("refs/heads/master"))
			for _, clock := range []int64{1700001490, 1700001500} {
				listings = 0
				assert.Empty(t, run(t, clock)["refs DLT/svc"])
				assert.Equal(t, 1, listings, "nothing changed: only the listing, no fetch")
			}
			server.gitHook.Store(nil)

			// the rule that kept release is removed: the next run follows Bitbucket's rewrite, tips unchanged
			_, err := db.GetEngine(db.DefaultContext).Where("repo_id = ? AND branch_name = ?", svc.ID, "release").Delete(new(git_model.ProtectedBranch))
			require.NoError(t, err)
			got = run(t, 1700001510)
			assert.Equal(t, migrations.BitbucketUpdated+": 1 branches updated, 0 new branches, 0 new tags; rewritten in Bitbucket and followed: release", got["refs DLT/svc"])
			assert.Equal(t, rewritten, local("refs/heads/release"))

			// a branch deleted in Bitbucket and in gitdepo is nothing to report
			git("update-ref", "refs/heads/short", master)
			git("update-server-info")
			assert.Equal(t, migrations.BitbucketUpdated+": 0 branches updated, 1 new branches, 0 new tags", run(t, 1700001515)["refs DLT/svc"])
			git("update-ref", "-d", "refs/heads/short")
			git("update-server-info")
			svcGit("update-ref", "-d", "refs/heads/short")
			got = run(t, 1700001520)
			assert.NotContains(t, got, "branch DLT/svc short")
			assert.Empty(t, unittest.AssertExistsAndLoadBean(t, &repo_model.BitbucketRef{RepoID: svc.ID, Name: "refs/heads/short"}).Bitbucket)

			// a tip that changes between the listing and the fetch is not applied
			git("update-ref", "refs/heads/race", master)
			git("update-server-info")
			listings = 0
			hook := func(w http.ResponseWriter, r *http.Request, slug string) bool {
				if strings.HasSuffix(r.URL.Path, "/info/refs") {
					if listings++; listings == 2 { // the fetch's
						git("update-ref", "refs/heads/race", merge)
						git("update-server-info")
					}
				}
				return false
			}
			server.gitHook.Store(&hook)
			got = run(t, 1700001560)
			server.gitHook.Store(nil)
			assert.Equal(t, migrations.BitbucketPartial+": changed in Bitbucket while reading: run the import again", got["branch DLT/svc race"])
			assert.Empty(t, local("refs/heads/race"))
			assert.Empty(t, svcGit("for-each-ref", gitmodule.BitbucketDeltaPrefix), "nothing is left in the temporary namespace")
			got = run(t, 1700001660)
			assert.Equal(t, migrations.BitbucketUpdated+": 0 branches updated, 1 new branches, 0 new tags", got["refs DLT/svc"], "the next run takes it")
			assert.Equal(t, merge, local("refs/heads/race"))
		})

		t.Run("a sync that failed after the refs moved is done by the next run", func(t *testing.T) {
			// as a run leaves it that moved race from master and failed before the sync and the push events
			require.NoError(t, repo_model.SetBitbucketRefsSyncOwed(db.DefaultContext, svc.ID, true))
			rec := unittest.AssertExistsAndLoadBean(t, &repo_model.BitbucketRef{RepoID: svc.ID, Name: "refs/heads/race"})
			_, err := repo_model.SetBitbucketRefSyncFrom(db.DefaultContext, svc.ID, rec, rec.Name, master)
			require.NoError(t, err)
			_, err = db.GetEngine(db.DefaultContext).Where("repo_id = ? AND name = ?", svc.ID, "race").Delete(new(git_model.Branch))
			require.NoError(t, err)
			pushes := func() int {
				return unittest.GetCount(t, &activities_model.Action{RepoID: svc.ID, OpType: activities_model.ActionMirrorSyncPush, RefName: "refs/heads/race"})
			}
			before := pushes()
			got := run(t, 1700001760)
			assert.NotContains(t, got, "refs DLT/svc", "nothing new in Bitbucket")
			unittest.AssertExistsAndLoadBean(t, &git_model.Branch{RepoID: svc.ID, Name: "race"})
			assert.False(t, unittest.AssertExistsAndLoadBean(t, &repo_model.BitbucketOrigin{RepoID: svc.ID}).RefsSyncOwed)
			assert.Greater(t, pushes(), before, "the push event of the earlier move is sent")
			unittest.AssertExistsAndLoadBean(t, &activities_model.Action{RepoID: svc.ID, OpType: activities_model.ActionMirrorSyncPush, RefName: "refs/heads/race", ActUserID: svc.OwnerID}) // pushed by the repository owner, as a mirror sync
			assert.Empty(t, unittest.AssertExistsAndLoadBean(t, &repo_model.BitbucketRef{ID: rec.ID}).SyncFrom)
			before = pushes()
			run(t, 1700001770)
			assert.Equal(t, before, pushes(), "sent once")
		})

		t.Run("a decline and reopen are on the timeline", func(t *testing.T) {
			git("update-ref", "refs/pull-requests/5/from", branch2)
			git("update-server-info")
			mu.Lock()
			pulls[5] = &bitbucketDeltaPull{ID: 5, Title: "Five", Body: "Body", State: "OPEN", Head: branch2, Updated: 1700001800000, Reopened: true}
			mu.Unlock()
			got := run(t, 1700001860)
			assert.Equal(t, migrations.BitbucketUpdated+": 0 updated, 1 new", got["pull_requests DLT/svc"])
			assert.Equal(t, []issues_model.CommentType{issues_model.CommentTypeClose, issues_model.CommentTypeReopen}, events(5))
			issue, _ := pull(5)
			assert.False(t, issue.IsClosed)
		})

		t.Run("a placeholder is merged into the person's account", func(t *testing.T) {
			actor := audit_model.WithCLI(db.DefaultContext)
			// alice's placeholder, as --import-users creates it
			placeholder := &user_model.User{Name: "bb-alice", Email: "bb-alice@example.com", ProhibitLogin: true}
			require.NoError(t, user_model.AdminCreateUser(actor, placeholder, &user_model.CreateUserOverwriteOptions{IsActive: optional.Some(false)}))
			require.NoError(t, db.Insert(db.DefaultContext, &user_model.BitbucketImportUser{Server: origin.Server, BitbucketID: 9, Slug: "alice", UserID: placeholder.ID}))
			bobPlaceholder := &user_model.User{Name: "bb-bob", Email: "bb-bob@example.com", ProhibitLogin: true}
			require.NoError(t, user_model.AdminCreateUser(actor, bobPlaceholder, &user_model.CreateUserOverwriteOptions{IsActive: optional.Some(false)}))
			require.NoError(t, db.Insert(db.DefaultContext, &user_model.BitbucketImportUser{Server: origin.Server, BitbucketID: 7, Slug: "bob", UserID: bobPlaceholder.ID}))
			// the same reaction from user4 itself, alice and bob on one pull request: user4 keeps one
			issue1, _ := pull(1)
			for _, r := range []*issues_model.Reaction{
				{Type: "heart", IssueID: issue1.ID, UserID: 4},
				{Type: "heart", IssueID: issue1.ID, UserID: user_model.GhostUserID, OriginalAuthorID: 9, OriginalAuthor: "alice"},
				{Type: "heart", IssueID: issue1.ID, UserID: user_model.GhostUserID, OriginalAuthorID: 7, OriginalAuthor: "bob"},
				{Type: "laugh", IssueID: issue1.ID, UserID: user_model.GhostUserID, OriginalAuthorID: 7, OriginalAuthor: "bob"},
			} {
				require.NoError(t, db.Insert(db.DefaultContext, r))
			}
			task := unittest.AssertExistsAndLoadBean(t, &issues_model.PullTask{IssueID: issue1.ID}, builder.Eq{"creator_id": user_model.GhostUserID})
			// a task user2 made in gitdepo from one of alice's imported comments stays user2's
			var aliceComment issues_model.Comment
			has, err := db.GetEngine(db.DefaultContext).Where("issue_id = ? AND original_author_id = 9 AND type = ?", issue1.ID, issues_model.CommentTypeComment).Get(&aliceComment)
			require.NoError(t, err)
			require.True(t, has)
			theirs := &issues_model.PullTask{IssueID: issue1.ID, CommentID: aliceComment.ID, Content: "theirs", CreatorID: 2, AssigneeID: 2}
			require.NoError(t, db.Insert(db.DefaultContext, theirs))
			require.EqualValues(t, user_model.GhostUserID, task.CreatorID, "bob's task, imported without a user")
			require.EqualValues(t, user_model.GhostUserID, task.AssigneeID, "assigned to alice's pull request's poster")
			authored := func(uid int64) (issues, comments int64) {
				issues, err := db.GetEngine(db.DefaultContext).Where("repo_id = ? AND poster_id = ?", svc.ID, uid).Count(new(issues_model.Issue))
				require.NoError(t, err)
				comments, err = db.GetEngine(db.DefaultContext).Table("comment").Join("INNER", "issue", "issue.id = comment.issue_id").
					Where("issue.repo_id = ? AND comment.poster_id = ?", svc.ID, uid).Count()
				require.NoError(t, err)
				return issues, comments
			}
			pulls, comments := authored(user_model.GhostUserID)
			require.Positive(t, pulls)
			require.Positive(t, comments)

			_, err = migrations.MergeBitbucketPlaceholder(db.DefaultContext, "user2", "user4")
			require.ErrorIs(t, err, util.ErrInvalidArgument, "an ordinary user is no placeholder")
			_, err = migrations.MergeBitbucketPlaceholder(db.DefaultContext, "bb-alice", "bb-alice")
			require.ErrorIs(t, err, util.ErrInvalidArgument, "never into itself or a disabled account")
			_, err = migrations.MergeBitbucketPlaceholder(db.DefaultContext, "bb-alice", "user1")
			require.ErrorIs(t, err, util.ErrInvalidArgument, "never into a site administrator")
			require.NoError(t, user_model.UpdateUserCols(actor, &user_model.User{ID: 5, IsRestricted: true}, "is_restricted"))
			_, err = migrations.MergeBitbucketPlaceholder(db.DefaultContext, "bb-alice", "user5")
			require.NoError(t, user_model.UpdateUserCols(actor, &user_model.User{ID: 5, IsRestricted: false}, "is_restricted"))
			require.ErrorIs(t, err, util.ErrInvalidArgument, "never into a restricted user")

			since := auditSinceID(t)
			counts, err := migrations.MergeBitbucketPlaceholder(db.DefaultContext, "bb-alice", "user4")
			require.NoError(t, err)
			gotPulls, gotComments := authored(4)
			assert.EqualValues(t, 5, gotPulls, "every pull request alice opened")
			assert.Equal(t, counts["issue"], gotPulls)
			assert.Equal(t, counts["comment"], gotComments)
			var left []*issues_model.Comment
			require.NoError(t, db.GetEngine(db.DefaultContext).Table("comment").Join("INNER", "issue", "issue.id = comment.issue_id").
				Where("issue.repo_id = ? AND comment.original_author_id = 9", svc.ID).Find(&left))
			assert.Empty(t, left, "alice's comments and timeline entries are user4's now")
			ghostPulls, _ := authored(user_model.GhostUserID)
			assert.Zero(t, ghostPulls)
			unittest.AssertExistsAndLoadBean(t, &user_model.BitbucketImportUser{BitbucketID: 9, UserID: 4}) // later imports map alice to user4
			e := auditOne(t, since, "account.user.placeholder_merged")
			assert.EqualValues(t, 4, e.TargetID)
			assert.Contains(t, e.Data, "bb-alice")
			assert.False(t, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: placeholder.ID}).IsActive, "the placeholder stays disabled")
			assert.True(t, unittest.AssertExistsAndLoadBean(t, &user_model.BitbucketImportUser{BitbucketID: 9}).Merged)
			assert.Equal(t, int64(4), unittest.AssertExistsAndLoadBean(t, &issues_model.PullTask{ID: task.ID}).AssigneeID)
			kept := unittest.AssertExistsAndLoadBean(t, &issues_model.PullTask{ID: theirs.ID})
			assert.Equal(t, int64(2), kept.CreatorID, "a task someone else made from alice's comment stays theirs")
			assert.Equal(t, int64(2), kept.AssigneeID)

			// a second placeholder into the same account, through the CLI and the internal route: its duplicate
			// reaction goes, the rest is user4's; a site administrator is refused there too
			out, err := runMainApp("admin", "bitbucket-merge-user", "--placeholder", "bb-bob", "--into", "user1")
			require.Error(t, err, out)
			assert.Contains(t, out, "site administrator")
			assert.False(t, unittest.AssertExistsAndLoadBean(t, &user_model.BitbucketImportUser{BitbucketID: 7}).Merged)
			out, err = runMainApp("admin", "bitbucket-merge-user", "--placeholder", "bb-bob", "--into", "user4")
			require.NoError(t, err, out)
			assert.Contains(t, out, "Merged bb-bob into user4")
			assert.True(t, unittest.AssertExistsAndLoadBean(t, &user_model.BitbucketImportUser{BitbucketID: 7, UserID: 4}).Merged)
			assert.Equal(t, 1, unittest.GetCount(t, &issues_model.Reaction{Type: "heart", IssueID: issue1.ID}))
			unittest.AssertExistsAndLoadBean(t, &issues_model.Reaction{Type: "heart", IssueID: issue1.ID, UserID: 4})
			unittest.AssertExistsAndLoadBean(t, &issues_model.Reaction{Type: "laugh", IssueID: issue1.ID, UserID: 4})
			assert.Equal(t, int64(4), unittest.AssertExistsAndLoadBean(t, &issues_model.PullTask{ID: task.ID}).CreatorID, "bob's task")
		})
	})
}

// What a Bitbucket import fetched and hasn't checked yet is the server's alone: clients neither see nor push it.
func TestBitbucketDeltaRefsReserved(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		repoPath := repo_model.RepoPath("user2", "repo1")
		repoGit := func(args ...string) (string, error) {
			out, err := exec.Command("git", append([]string{"-C", repoPath}, args...)...).CombinedOutput()
			return strings.TrimSpace(string(out)), err
		}
		master, err := repoGit("rev-parse", "master")
		require.NoError(t, err)
		_, err = repoGit("update-ref", gitmodule.BitbucketDeltaPrefix+"heads/x", master)
		require.NoError(t, err)
		defer func() {
			_, err := repoGit("update-ref", "-d", gitmodule.BitbucketDeltaPrefix+"heads/x")
			require.NoError(t, err)
		}()

		dir := t.TempDir()
		v := *u
		v.Path = "user2/repo1.git"
		v.User = url.UserPassword("user2", userPassword)
		doGitClone(dir, &v)(t)
		out, _, err := gitmodule.NewCommand(gitmodule.DefaultContext, "ls-remote", "origin").RunStdString(&gitmodule.RunOpts{Dir: dir})
		require.NoError(t, err)
		assert.Contains(t, out, "refs/heads/master")
		assert.NotContains(t, out, gitmodule.BitbucketDeltaPrefix, "hidden from fetches")

		for _, ref := range []string{"HEAD:" + gitmodule.BitbucketDeltaPrefix + "heads/x", "HEAD:" + gitmodule.BitbucketDeltaPrefix + "heads/y", ":" + gitmodule.BitbucketDeltaPrefix + "heads/x"} {
			stderr, err := gitPush(t, dir, "origin", ref)
			require.Error(t, err, ref)
			assert.Contains(t, stderr, "a hidden ref", ref)
		}
		_, err = repoGit("rev-parse", "--verify", gitmodule.BitbucketDeltaPrefix+"heads/y")
		require.Error(t, err)

		// the hook refuses it too, should git ever let one through
		extra := private.HookPreReceive(t.Context(), repoIDByName(t, "user2", "repo1"), private.HookOptions{
			OldCommitIDs: []string{gitmodule.Sha1ObjectFormat.EmptyObjectID().String()}, NewCommitIDs: []string{master},
			RefFullNames: []gitmodule.RefName{gitmodule.RefName(gitmodule.BitbucketDeltaPrefix + "heads/y")}, UserID: 2, UserName: "user2",
		})
		require.Error(t, extra.Error)
		assert.Contains(t, extra.UserMsg, "is written by the server only")
	})
}
