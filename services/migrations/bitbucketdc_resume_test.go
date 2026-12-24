// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	base "forgejo.org/modules/migration"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/services/migrations/allowlist"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBitbucketImportCursor(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	const server = "https://bb.example.com"

	c, err := repo_model.StartBitbucketImportCursor(ctx, server, "PAY", "api")
	require.NoError(t, err)
	assert.Equal(t, repo_model.BitbucketPhaseGit, c.Phase)

	r := &bitbucketResume{ctx: ctx, cursor: c}
	r.messenger("migrate.in_progress.git")
	r.messenger("migrate.in_progress.pulls")
	r.last = 7
	r.messenger("migrate.in_progress.pulls.progress", 2)
	require.NoError(t, r.err)
	got, err := repo_model.GetBitbucketImportCursor(ctx, server, "PAY", "api")
	require.NoError(t, err)
	assert.Equal(t, repo_model.BitbucketPhasePullRequests, got.Phase)
	assert.EqualValues(t, 7, got.PullRequest)
	assert.Equal(t, "resumed after pull request #7", describeBitbucketCursor(got))

	r.messenger("migrate.in_progress.pulls", 0) // a resumed run announces the pull requests again: the cursor stays
	got, err = repo_model.GetBitbucketImportCursor(ctx, server, "PAY", "api")
	require.NoError(t, err)
	assert.EqualValues(t, 7, got.PullRequest)

	// the origin and the end of the cursor are one write
	c, err = repo_model.GetBitbucketImportCursor(ctx, server, "PAY", "api")
	require.NoError(t, err)
	c.RepoID = 1
	require.NoError(t, repo_model.FinishBitbucketImport(ctx, c))
	got, err = repo_model.GetBitbucketImportCursor(ctx, server, "PAY", "api")
	require.NoError(t, err)
	assert.Nil(t, got)
	unittest.AssertExistsAndLoadBean(t, &repo_model.BitbucketOrigin{RepoID: 1, ProjectKey: "PAY", Slug: "api", Server: server})

	c, err = repo_model.StartBitbucketImportCursor(ctx, server, "PAY", "api")
	require.NoError(t, err)
	c.RepoID = 1
	require.Error(t, repo_model.FinishBitbucketImport(ctx, c), "a second origin of the same repository")
	got, err = repo_model.GetBitbucketImportCursor(ctx, server, "PAY", "api")
	require.NoError(t, err)
	assert.NotNil(t, got, "the cursor stays when the origin can't be written")

	for phase, want := range map[string]string{
		repo_model.BitbucketPhaseGit:          "resumed at the git data",
		repo_model.BitbucketPhasePullRequests: "resumed at the pull requests",
		repo_model.BitbucketPhaseStatuses:     "resumed at the build statuses",
	} {
		assert.Equal(t, want, describeBitbucketCursor(&repo_model.BitbucketImportCursor{Phase: phase}))
	}
}

// bitbucketPRServer serves the pull requests with the given IDs, in that order, two per page, each with an outdated
// inline comment, which adds a note.
func bitbucketPRServer(t *testing.T, ids []int64, activities *atomic.Int32) *httptest.Server {
	return bitbucketPRServerFunc(t, func(int) []int64 { return ids }, activities)
}

// bitbucketPRServerFunc serves the pull requests listIDs returns, given the start of the page asked for.
func bitbucketPRServerFunc(t *testing.T, listIDs func(start int) []int64, activities *atomic.Int32) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/api/1.0/projects/PROJ/repos/myrepo/pull-requests", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "OLDEST", r.URL.Query().Get("order"))
		start, _ := strconv.Atoi(r.URL.Query().Get("start"))
		ids := listIDs(start)
		start = min(start, len(ids))
		end := min(start+2, len(ids))
		values := ""
		for i, id := range ids[start:end] {
			if i > 0 {
				values += ","
			}
			values += fmt.Sprintf(`{"id": %d, "title": "PR %d", "state": "OPEN", "createdDate": 1704067200000, "updatedDate": 1704067200000,
				"fromRef": {"displayId": "f%d", "repository": {"slug": "myrepo", "project": {"key": "PROJ"}}},
				"toRef": {"displayId": "main", "repository": {"slug": "myrepo", "project": {"key": "PROJ"}}},
				"author": {"user": {"id": 9, "name": "alice"}}}`, id, id, id)
		}
		_, _ = fmt.Fprintf(w, `{"isLastPage": %t, "nextPageStart": %d, "values": [%s]}`, end == len(ids), end, values)
	})
	mux.HandleFunc("/rest/api/1.0/projects/PROJ/repos/myrepo/pull-requests/", func(w http.ResponseWriter, r *http.Request) {
		activities.Add(1)
		_, _ = io.WriteString(w, `{"isLastPage": true, "values": [{"id": 1, "action": "COMMENTED", "commentAction": "ADDED",
			"comment": {"id": 1, "text": "gone", "author": {"id": 9, "name": "alice"}},
			"commentAnchor": {"path": "a", "line": 1, "orphaned": true}}]}`)
	})
	return httptest.NewServer(mux)
}

func TestBitbucketResumePullRequests(t *testing.T) {
	defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) })()

	read := func(t *testing.T, ids []int64, cursor int64) ([]int64, int32, error) {
		var activities atomic.Int32
		server := bitbucketPRServer(t, ids, &activities)
		defer server.Close()
		resume := &bitbucketResume{cursor: &repo_model.BitbucketImportCursor{Phase: repo_model.BitbucketPhasePullRequests, PullRequest: cursor}}
		downloader, err := (&BitbucketDataCenterDownloaderFactory{}).New(withBitbucketResume(t.Context(), resume), base.MigrateOptions{CloneAddr: server.URL + "/scm/PROJ/myrepo.git"})
		require.NoError(t, err)
		var got []int64
		for page := 1; ; page++ {
			prs, isEnd, err := downloader.GetPullRequests(page, 2)
			if err != nil {
				return got, activities.Load(), err
			}
			for _, pr := range prs {
				got = append(got, pr.Number)
			}
			if isEnd {
				return got, activities.Load(), nil
			}
		}
	}

	t.Run("a fresh import reads every pull request", func(t *testing.T) {
		got, activities, err := read(t, []int64{1, 2, 3, 5, 6}, 0)
		require.NoError(t, err)
		assert.Equal(t, []int64{1, 2, 3, 5, 6}, got)
		assert.EqualValues(t, 5, activities)
	})

	t.Run("a resumed import skips the pull requests the cursor covers, without reading their activities", func(t *testing.T) {
		got, activities, err := read(t, []int64{1, 2, 3, 5, 6}, 3)
		require.NoError(t, err)
		assert.Equal(t, []int64{5, 6}, got)
		assert.EqualValues(t, 2, activities)
	})

	t.Run("everything imported", func(t *testing.T) {
		got, _, err := read(t, []int64{1, 2, 3}, 3)
		require.NoError(t, err)
		assert.Empty(t, got)
	})

	t.Run("pull requests out of order stop the import", func(t *testing.T) {
		_, _, err := read(t, []int64{1, 4, 2}, 0)
		require.ErrorContains(t, err, "pull request 2 listed after 4")
	})

	t.Run("a failed cursor update stops the next page", func(t *testing.T) {
		var activities atomic.Int32
		server := bitbucketPRServer(t, []int64{1, 2, 3}, &activities)
		defer server.Close()
		resume := &bitbucketResume{cursor: &repo_model.BitbucketImportCursor{}, err: assert.AnError}
		downloader, err := (&BitbucketDataCenterDownloaderFactory{}).New(withBitbucketResume(t.Context(), resume), base.MigrateOptions{CloneAddr: server.URL + "/scm/PROJ/myrepo.git"})
		require.NoError(t, err)
		_, _, err = downloader.GetPullRequests(1, 2)
		require.ErrorIs(t, err, assert.AnError)
	})

	t.Run("a page retried after a failure starts where it did", func(t *testing.T) {
		var activities, fail atomic.Int32
		fail.Store(1)
		ids := []int64{1, 2, 3, 4}
		mux := http.NewServeMux()
		inner := bitbucketPRServer(t, ids, &activities)
		defer inner.Close()
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/rest/api/1.0/projects/PROJ/repos/myrepo/pull-requests/3/activities" && fail.Add(-1) == 0 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			inner.Config.Handler.ServeHTTP(w, r)
		})
		server := httptest.NewServer(mux)
		defer server.Close()
		resume := &bitbucketResume{cursor: &repo_model.BitbucketImportCursor{}}
		downloader, err := (&BitbucketDataCenterDownloaderFactory{}).New(withBitbucketResume(t.Context(), resume), base.MigrateOptions{CloneAddr: server.URL + "/scm/PROJ/myrepo.git"})
		require.NoError(t, err)
		prs, _, err := downloader.GetPullRequests(1, 2)
		require.NoError(t, err)
		require.Len(t, prs, 2)
		_, _, err = downloader.GetPullRequests(2, 2)
		require.Error(t, err)
		prs, isEnd, err := downloader.GetPullRequests(2, 2) // as the retry downloader does
		require.NoError(t, err)
		assert.False(t, isEnd)
		require.Len(t, prs, 1, "2 again, overlapping the first page, and 3")
		assert.EqualValues(t, 3, prs[0].Number)
		assert.EqualValues(t, 3, resume.last)
		prs, isEnd, err = downloader.GetPullRequests(3, 2)
		require.NoError(t, err)
		assert.True(t, isEnd)
		require.Len(t, prs, 1)
		assert.EqualValues(t, 4, prs[0].Number)
		assert.EqualValues(t, 4, resume.last)
	})

	readAll := func(t *testing.T, downloader base.Downloader, perPage int) ([]int64, error) {
		var got []int64
		for page := 1; ; page++ {
			prs, isEnd, err := downloader.GetPullRequests(page, perPage)
			if err != nil {
				return got, err
			}
			for _, pr := range prs {
				got = append(got, pr.Number)
			}
			if isEnd {
				return got, nil
			}
		}
	}

	t.Run("a pull request deleted in Bitbucket between pages shifts none out of reach", func(t *testing.T) {
		var activities atomic.Int32
		ids := []int64{1, 2, 3, 4, 5, 6}
		server := bitbucketPRServerFunc(t, func(start int) []int64 {
			if start > 0 {
				return ids[1:] // 1 was deleted once the first page was read
			}
			return ids
		}, &activities)
		defer server.Close()
		notes := &bitbucketNotes{}
		downloader, err := (&BitbucketDataCenterDownloaderFactory{}).New(withBitbucketNotes(t.Context(), notes), base.MigrateOptions{CloneAddr: server.URL + "/scm/PROJ/myrepo.git"})
		require.NoError(t, err)
		got, err := readAll(t, downloader, 50) // the server serves 2 whatever the limit, as Bitbucket caps it
		require.NoError(t, err)
		assert.Equal(t, ids, got, "each once, 3 included")
		assert.EqualValues(t, 6, activities.Load(), "the activities of a pull request read twice are not fetched again")
		assert.Len(t, notes.prs, 6, "one note per pull request")
	})

	t.Run("a page that doesn't move on stops the import", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/rest/api/1.0/projects/PROJ/repos/myrepo/pull-requests", func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"isLastPage": false, "nextPageStart": 0, "values": []}`)
		})
		server := httptest.NewServer(mux)
		defer server.Close()
		downloader, err := (&BitbucketDataCenterDownloaderFactory{}).New(t.Context(), base.MigrateOptions{CloneAddr: server.URL + "/scm/PROJ/myrepo.git"})
		require.NoError(t, err)
		_, err = readAll(t, downloader, 2)
		require.ErrorContains(t, err, "the next page starts at 0, not after 0")
	})

	t.Run("a retried page adds its notes once", func(t *testing.T) {
		var activities, fail atomic.Int32
		fail.Store(1)
		inner := bitbucketPRServer(t, []int64{1, 2, 3, 4}, &activities)
		defer inner.Close()
		mux := http.NewServeMux()
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/rest/api/1.0/projects/PROJ/repos/myrepo/pull-requests/2/activities" && fail.Add(-1) == 0 {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			inner.Config.Handler.ServeHTTP(w, r)
		})
		server := httptest.NewServer(mux)
		defer server.Close()
		notes := &bitbucketNotes{}
		downloader, err := (&BitbucketDataCenterDownloaderFactory{}).New(withBitbucketNotes(t.Context(), notes), base.MigrateOptions{CloneAddr: server.URL + "/scm/PROJ/myrepo.git"})
		require.NoError(t, err)
		_, _, err = downloader.GetPullRequests(1, 2)
		require.Error(t, err)
		assert.Empty(t, notes.prs)
		got, err := readAll(t, downloader, 2)
		require.NoError(t, err)
		assert.Equal(t, []int64{1, 2, 3, 4}, got)
		var numbers []int64
		for _, n := range notes.prs {
			numbers = append(numbers, n.Number)
		}
		assert.Equal(t, []int64{1, 2, 3, 4}, numbers)
	})
}
