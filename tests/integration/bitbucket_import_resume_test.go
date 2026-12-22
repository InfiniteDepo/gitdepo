// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	admin_model "forgejo.org/models/admin"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/services/migrations"
	"forgejo.org/services/migrations/allowlist"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serveBitbucketPullRequests makes the mock serve five pull requests of every repository of project RES, two per page
// whatever the limit, each with a comment, a reply and an approval. Before the activities of pull request
// interruptAt, it calls interrupt and waits until the request is cancelled. Writes are recorded in writes; a PUT
// of a repository named in refuse gets a 403.
func serveBitbucketPullRequests(t *testing.T, m *bitbucketMock, interruptAt *atomic.Int64, interrupt func(), writes *sync.Map, refuse ...string) {
	t.Helper()
	sha := func(ref string) string {
		out, err := exec.Command("git", "-C", m.bare, "rev-parse", ref).Output()
		require.NoError(t, err)
		return strings.TrimSpace(string(out))
	}
	master, branch2 := sha("master"), sha("branch2")
	m.restHook.Store(new(func(w http.ResponseWriter, r *http.Request, rest []string) bool {
		if r.Method != http.MethodGet {
			writes.Store(r.Method+" "+strings.Join(rest, "/"), true)
			if r.Method == http.MethodPut && len(rest) == 4 && slices.Contains(refuse, rest[3]) {
				w.WriteHeader(http.StatusForbidden)
			} else {
				_, _ = w.Write([]byte(`{}`))
			}
			return true
		}
		if len(rest) < 5 || !strings.EqualFold(rest[1], "RES") || rest[4] != "pull-requests" {
			return false
		}
		slug := rest[3]
		ref := func(branch, commit string) map[string]any {
			return map[string]any{"displayId": branch, "latestCommit": commit, "repository": map[string]any{"slug": slug, "project": map[string]string{"key": "RES"}}}
		}
		user := func(id int, name string) map[string]any {
			return map[string]any{"id": id, "name": name, "emailAddress": name + "@example.com"}
		}
		if len(rest) == 5 {
			start, _ := strconv.Atoi(r.URL.Query().Get("start"))
			values := []map[string]any{}
			for id := start + 1; id <= min(start+2, 5); id++ {
				values = append(values, map[string]any{
					"id": id, "title": fmt.Sprintf("Change %d", id), "description": "Body", "state": "MERGED",
					"createdDate": 1700000000000 + id*1000, "updatedDate": 1700000000000 + id*1000, "closedDate": 1700000000000 + id*1000,
					"author": map[string]any{"user": user(9, "alice")}, "fromRef": ref("branch2", branch2), "toRef": ref("master", master),
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"isLastPage": start+2 >= 5, "nextPageStart": start + 2, "values": values})
			return true
		}
		if len(rest) == 7 && rest[6] == "activities" {
			id, _ := strconv.ParseInt(rest[5], 10, 64)
			if id == interruptAt.Load() {
				interrupt()
				select { // until the run gives up on the request
				case <-r.Context().Done():
				case <-time.After(30 * time.Second):
				}
				return true
			}
			at := 1700000000000 + id*1000
			comment := map[string]any{
				"id": id * 10, "text": fmt.Sprintf("Comment on %d", id), "author": user(9, "alice"), "createdDate": at + 1, "updatedDate": at + 1,
				"comments": []map[string]any{{"id": id*10 + 1, "text": fmt.Sprintf("Reply on %d", id), "author": user(7, "bob"), "createdDate": at + 2, "updatedDate": at + 2}},
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"isLastPage": true, "values": []map[string]any{ // newest first
				{"id": id*100 + 2, "action": "APPROVED", "createdDate": at + 3, "user": user(7, "bob")},
				{"id": id*100 + 1, "action": "COMMENTED", "commentAction": "ADDED", "createdDate": at + 1, "user": user(9, "alice"), "comment": comment},
			}})
			return true
		}
		return false
	}))
}

// bitbucketPullRequestDump lists the pull requests of a repository with their comments, reviews and refs, in a form
// that doesn't depend on row IDs, so two imports of the same data compare equal.
var commentLink = regexp.MustCompile(`http://\S+#issuecomment-\d+`)

func bitbucketPullRequestDump(t *testing.T, repo *repo_model.Repository) []string {
	t.Helper()
	var rows []struct {
		Index   int64
		Kind    string
		Type    int
		Text    string
		Who     string
		Created int64
	}
	require.NoError(t, db.GetEngine(db.DefaultContext).SQL(`
		SELECT issue.`+"`index`"+` AS "index", 'pull' AS kind, issue.is_closed AS type, issue.name AS text, issue.original_author AS who, issue.created_unix AS created FROM issue WHERE issue.repo_id = ?
		UNION ALL SELECT issue.`+"`index`"+`, 'comment', comment.type, comment.content, comment.original_author, comment.created_unix FROM comment JOIN issue ON issue.id = comment.issue_id WHERE issue.repo_id = ?
		UNION ALL SELECT issue.`+"`index`"+`, 'review', review.type, review.content, review.original_author, review.created_unix FROM review JOIN issue ON issue.id = review.issue_id WHERE issue.repo_id = ?
		UNION ALL SELECT issue.`+"`index`"+`, pull_request.base_branch, pull_request.has_merged, pull_request.merged_commit_id, '', pull_request.merged_unix FROM pull_request JOIN issue ON issue.id = pull_request.issue_id WHERE issue.repo_id = ?`,
		repo.ID, repo.ID, repo.ID, repo.ID).Find(&rows))
	var dump []string
	for _, r := range rows {
		text := commentLink.ReplaceAllString(r.Text, "<link>") // the ID of the quoted comment and the repository path differ
		dump = append(dump, fmt.Sprintf("#%d %s %d %q %s %d", r.Index, r.Kind, r.Type, text, r.Who, r.Created))
	}
	out, err := exec.Command("git", "-C", repo.RepoPath(), "for-each-ref", "--format=%(refname) %(objectname)", "refs/pull/").Output()
	require.NoError(t, err)
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		dump = append(dump, "ref "+line)
	}
	slices.Sort(dump)
	return dump
}

func TestBitbucketImportResume(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) })()
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowUnencrypted, true, func() { require.NoError(t, allowlist.Init()) })()
		ctx := t.Context()
		repos := map[string][]string{"RES": {"svc"}}
		server := newBitbucketMock(t, map[string]string{"RES": "Resume"}, repos)
		defer server.Close()
		var interruptAt atomic.Int64
		var cancelRun context.CancelFunc
		var writes sync.Map
		serveBitbucketPullRequests(t, server, &interruptAt, func() { cancelRun() }, &writes, "lib")
		opts := migrations.BitbucketImportOptions{Server: server.URL, Token: bitbucketTestToken, Projects: []string{"RES"}, PullRequests: true}
		statuses := func(report *migrations.BitbucketImportReport) map[string]string {
			s := map[string]string{}
			for _, item := range report.Items {
				s[item.Kind+" "+item.Bitbucket] = item.Status
			}
			return s
		}

		// the reference: the same data imported in one go, from another server, into org6
		clean := newBitbucketMock(t, map[string]string{"RES": "Resume"}, map[string][]string{"RES": {"svc"}})
		defer clean.Close()
		var never atomic.Int64
		serveBitbucketPullRequests(t, clean, &never, func() {}, &sync.Map{})
		report, err := migrations.ImportBitbucket(ctx, "user1", "org6", migrations.BitbucketImportOptions{Server: clean.URL, Token: bitbucketTestToken, PullRequests: true})
		require.NoError(t, err)
		require.Equal(t, migrations.BitbucketCreated, statuses(report)["repository RES/svc"])
		reference, err := repo_model.GetRepositoryByPath(ctx, 6, "resume", "svc")
		require.NoError(t, err)
		want := bitbucketPullRequestDump(t, reference)
		for id := 1; id <= 5; id++ {
			for _, row := range []string{
				fmt.Sprintf(`#%d pull 1 "Change %d" alice`, id, id),
				fmt.Sprintf(`#%d comment 0 "Comment on %d" alice`, id, id),
				fmt.Sprintf(`#%d comment 0 "@alice wrote in <link>:\n> Comment on %d\n\nReply on %d" bob`, id, id, id),
				fmt.Sprintf(`#%d review 1 "" bob`, id),
			} {
				assert.Len(t, slices.DeleteFunc(slices.Clone(want), func(s string) bool { return !strings.HasPrefix(s, row) }), 1, row)
			}
		}

		var svc *repo_model.Repository
		t.Run("a run interrupted during the pull requests keeps them for the next", func(t *testing.T) {
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			cancelRun = cancel
			interruptAt.Store(5) // on the third page: the first two are stored whole
			report, err := migrations.ImportBitbucket(runCtx, "user1", "org3", opts)
			require.NoError(t, err)
			item := statuses(report)
			assert.Equal(t, migrations.BitbucketFailed, item["repository RES/svc"])

			svc, err = repo_model.GetRepositoryByPath(db.DefaultContext, 3, "resume", "svc")
			require.NoError(t, err)
			assert.Equal(t, repo_model.RepositoryBeingMigrated, svc.Status)
			cursor, err := repo_model.GetBitbucketImportCursor(db.DefaultContext, server.URL, "RES", "svc")
			require.NoError(t, err)
			require.NotNil(t, cursor)
			assert.Equal(t, svc.ID, cursor.RepoID)
			assert.Equal(t, repo_model.BitbucketPhasePullRequests, cursor.Phase)
			assert.EqualValues(t, 4, cursor.PullRequest)
			assert.Equal(t, 4, unittest.GetCount(t, &issues_model.Issue{RepoID: svc.ID}))
			unittest.AssertNotExistsBean(t, &repo_model.BitbucketOrigin{RepoID: svc.ID})
		})

		t.Run("a dry run shows what is resumed and writes nothing", func(t *testing.T) {
			before := countBitbucketImportRows(t)
			report, err := migrations.ImportBitbucket(ctx, "user1", "org3", migrations.BitbucketImportOptions{Server: server.URL, Token: bitbucketTestToken, Projects: []string{"RES"}, DryRun: true, ArchiveSource: true})
			require.NoError(t, err)
			assert.Equal(t, migrations.BitbucketResumed, statuses(report)["repository RES/svc"])
			assert.Equal(t, migrations.BitbucketPlanned, statuses(report)["archive RES/svc"])
			assert.Equal(t, before, countBitbucketImportRows(t))
		})

		t.Run("the run resumes after the last batch stored whole, with no duplicate", func(t *testing.T) {
			// a crash after the second batch was stored but before its cursor was: pull requests 3 and 4 are in the
			// database and must not be there twice
			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE bitbucket_import_cursor SET pull_request = 2 WHERE repo_id = ?", svc.ID)
			require.NoError(t, err)
			// lib crashed right after it was created, before its ID was recorded in its cursor
			repos["RES"] = []string{"lib", "svc"}
			group := unittest.AssertExistsAndLoadBean(t, &repo_model.RepoGroup{OwnerID: 3, LowerName: "resume"})
			_, err = repo_model.StartBitbucketImportCursor(db.DefaultContext, server.URL, "RES", "lib")
			require.NoError(t, err)
			lib, err := repo_service.CreateRepositoryDirectly(audit_model.WithSystem(db.DefaultContext, "test"), unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1}),
				unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3}), repo_service.CreateRepoOptions{
					Name: "lib", GroupID: group.ID, OriginalURL: server.URL + "/projects/RES/repos/lib/browse",
					GitServiceType: structs.BitbucketDataCenterService, IsPrivate: true, Status: repo_model.RepositoryBeingMigrated,
				})
			require.NoError(t, err)

			// a repository a migration task fills is never taken over, even one of the same Bitbucket repository
			task := &admin_model.Task{RepoID: lib.ID, Type: structs.TaskTypeMigrateRepo, Status: structs.TaskStatusRunning, DoerID: 1, OwnerID: 3}
			require.NoError(t, db.Insert(db.DefaultContext, task))
			report, err := migrations.ImportBitbucket(ctx, "user1", "org3", migrations.BitbucketImportOptions{Server: server.URL, Token: bitbucketTestToken, Projects: []string{"RES"}, DryRun: true})
			require.NoError(t, err)
			assert.Equal(t, migrations.BitbucketConflict, statuses(report)["repository RES/lib"])
			_, err = db.DeleteByID[admin_model.Task](db.DefaultContext, task.ID)
			require.NoError(t, err)

			interruptAt.Store(0)
			resumed := opts
			resumed.ArchiveSource = true
			report, err = migrations.ImportBitbucket(ctx, "user1", "org3", resumed)
			require.NoError(t, err)
			assert.False(t, report.Blocked)
			item := statuses(report)
			assert.Equal(t, migrations.BitbucketCreated, item["repository RES/svc"])
			assert.Equal(t, migrations.BitbucketCreated, item["repository RES/lib"])
			for _, it := range report.Items {
				switch it.Kind + " " + it.Bitbucket {
				case "repository RES/svc":
					assert.Equal(t, "resumed after pull request #2", it.Reason)
				case "repository RES/lib":
					assert.Equal(t, "resumed at the git data", it.Reason)
				case "archive RES/svc":
					assert.Equal(t, migrations.BitbucketCreated, it.Status, it.Reason)
				case "archive RES/lib":
					assert.Equal(t, migrations.BitbucketSkipped, it.Status, "a refusal is a warning")
					assert.Contains(t, it.Reason, "status 403")
				}
			}

			svc = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: svc.ID})
			assert.Equal(t, repo_model.RepositoryReady, svc.Status)
			assert.Equal(t, want, bitbucketPullRequestDump(t, svc), "the same pull requests, comments, reviews and refs as an import in one go")
			lib, err = repo_model.GetRepositoryByPath(db.DefaultContext, 3, "resume", "lib")
			require.NoError(t, err)
			assert.Equal(t, want, bitbucketPullRequestDump(t, lib))
			for _, repo := range []*repo_model.Repository{svc, lib} {
				unittest.AssertExistsAndLoadBean(t, &repo_model.BitbucketOrigin{RepoID: repo.ID})
				unittest.AssertNotExistsBean(t, &repo_model.BitbucketImportCursor{RepoID: repo.ID})
			}

			var written []string
			writes.Range(func(k, _ any) bool {
				written = append(written, k.(string))
				return true
			})
			slices.Sort(written)
			assert.Equal(t, []string{"PUT projects/RES/repos/lib", "PUT projects/RES/repos/svc"}, written, "archiving is the only write in Bitbucket")
		})

		t.Run("a repository that can't be created leaves no cursor", func(t *testing.T) {
			org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
			require.NoError(t, user_model.UpdateUserCols(audit_model.WithSystem(db.DefaultContext, "test"), &user_model.User{ID: 3, MaxRepoCreation: org.NumRepos}, "max_repo_creation"))
			defer func() {
				require.NoError(t, user_model.UpdateUserCols(audit_model.WithSystem(db.DefaultContext, "test"), &user_model.User{ID: 3, MaxRepoCreation: org.MaxRepoCreation}, "max_repo_creation"))
				repos["RES"] = []string{"lib", "svc"}
			}()
			repos["RES"] = []string{"lib", "new", "svc"}
			report, err := migrations.ImportBitbucket(ctx, "user2", "org3", opts)
			require.NoError(t, err)
			assert.Equal(t, migrations.BitbucketFailed, statuses(report)["repository RES/new"])
			cursor, err := repo_model.GetBitbucketImportCursor(db.DefaultContext, server.URL, "RES", "new")
			require.NoError(t, err)
			assert.Nil(t, cursor, "a cursor naming no repository would resume nothing")
		})

		t.Run("a run after the import reuses everything and writes nothing", func(t *testing.T) {
			before := countBitbucketImportRows(t)
			report, err := migrations.ImportBitbucket(ctx, "user1", "org3", opts)
			require.NoError(t, err)
			for _, item := range report.Items {
				assert.Equal(t, migrations.BitbucketReused, item.Status, item.Kind+" "+item.Bitbucket)
			}
			assert.Equal(t, before, countBitbucketImportRows(t))
		})
	})
}
