// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/services/migrations"
	"forgejo.org/services/migrations/allowlist"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	Updated   int64
	Reviewers []map[string]any
	Comments  []*bitbucketDeltaComment
}

func bitbucketDeltaUser(id int, name string) map[string]any {
	return map[string]any{"id": id, "name": name, "emailAddress": name + "@example.com"}
}

// serveBitbucketDeltaPulls makes the mock serve the pull requests of DLT/svc as pulls holds them at each request.
func serveBitbucketDeltaPulls(m *bitbucketMock, mu *sync.Mutex, pulls map[int64]*bitbucketDeltaPull, master string) {
	m.restHook.Store(new(func(w http.ResponseWriter, r *http.Request, rest []string) bool {
		if len(rest) < 5 || !strings.EqualFold(rest[1], "DLT") || rest[4] != "pull-requests" {
			return false
		}
		mu.Lock()
		defer mu.Unlock()
		ref := func(branch, commit string) map[string]any {
			return map[string]any{"displayId": branch, "latestCommit": commit, "repository": map[string]any{"slug": "svc", "project": map[string]string{"key": "DLT"}}}
		}
		if len(rest) == 5 {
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
				values = append(values, v)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"isLastPage": true, "values": values})
			return true
		}
		if len(rest) == 7 && rest[6] == "activities" {
			id, _ := strconv.ParseInt(rest[5], 10, 64)
			values := []map[string]any{}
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
		git := func(args ...string) string {
			out, err := exec.Command("git", append([]string{"-C", server.bare}, args...)...).CombinedOutput()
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
		var mu sync.Mutex
		pulls := map[int64]*bitbucketDeltaPull{
			1: {
				ID: 1, Title: "One", Body: "Body", State: "OPEN", Head: branch2, Updated: 1700000200000,
				Reviewers: []map[string]any{{"user": bob, "status": "UNAPPROVED"}},
				Comments:  []*bitbucketDeltaComment{comment(10, "Comment", alice, comment(11, "Reply", bob)), task},
			},
			2: {ID: 2, Title: "Two", Body: "Body", State: "OPEN", Head: branch2, Updated: 1700000200001, Comments: []*bitbucketDeltaComment{comment(20, "Twenty", alice)}},
			3: {ID: 3, Title: "Three", Body: "Body", State: "MERGED", Head: branch2, Updated: 1700000150000, Comments: []*bitbucketDeltaComment{comment(30, "Thirty", alice)}},
		}
		serveBitbucketDeltaPulls(server, &mu, pulls, master)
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
		assert.EqualValues(t, 1700000200001, origin.PullUpdated, "the cursor is the latest updatedDate imported")
		assert.Equal(t, 3, unittest.GetCount(t, &repo_model.BitbucketImported{RepoID: svc.ID, Kind: repo_model.BitbucketImportedPull}))
		assert.Equal(t, 5, unittest.GetCount(t, &repo_model.BitbucketImported{RepoID: svc.ID, Kind: repo_model.BitbucketImportedComment}))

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
			assert.Equal(t, []string{"Twenty (gitdepo)"}, texts(2))

			issue4, _ := pull(4)
			assert.Equal(t, "Four", issue4.Title)
			assert.Equal(t, []string{"Forty"}, texts(4))
			assert.EqualValues(t, 1700000300002, unittest.AssertExistsAndLoadBean(t, &repo_model.BitbucketOrigin{RepoID: svc.ID}).PullUpdated)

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
			mu.Unlock()
			report, err := migrations.ImportBitbucket(ctx, "user1", "org3", opts)
			require.NoError(t, err)
			assert.Equal(t, migrations.BitbucketUpdated+": 1 updated, 0 new", items(report)["pull_requests DLT/svc"])
			issue1, pr1 := pull(1)
			assert.True(t, issue1.IsClosed)
			assert.True(t, pr1.HasMerged)
			assert.EqualValues(t, 1700000400, pr1.MergedUnix)
		})
	})
}
