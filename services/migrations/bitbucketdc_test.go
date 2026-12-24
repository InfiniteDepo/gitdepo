// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package migrations

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	base "forgejo.org/modules/migration"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/services/migrations/allowlist"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseBitbucketDataCenterURL(t *testing.T) {
	cases := []struct {
		url     string
		base    string
		project string
		repo    string
	}{
		{"https://bitbucket.example.com/scm/PROJ/myrepo.git", "https://bitbucket.example.com", "PROJ", "myrepo"},
		{"https://bitbucket.example.com/context/scm/PROJ/myrepo.git", "https://bitbucket.example.com/context", "PROJ", "myrepo"},
	}
	for _, c := range cases {
		u, err := url.Parse(c.url)
		require.NoError(t, err)
		baseURL, project, repo, err := parseBitbucketDataCenterURL(u)
		require.NoError(t, err, c.url)
		assert.Equal(t, c.base, baseURL.String(), c.url)
		assert.Equal(t, c.project, project, c.url)
		assert.Equal(t, c.repo, repo, c.url)
	}

	for _, invalid := range []string{
		"https://bitbucket.example.com/unexpected/path",
		"https://bitbucket.example.com/projects/PROJ/repos/myrepo/browse",
		"https://bitbucket.example.com/scm/onlyproject",
	} {
		u, err := url.Parse(invalid)
		require.NoError(t, err)
		_, _, _, err = parseBitbucketDataCenterURL(u)
		require.Error(t, err, invalid)
	}
}

func TestBitbucketDataCenterFormatCloneURL(t *testing.T) {
	d := &BitbucketDataCenterDownloader{}

	// a token is sent as a bearer by the clone, never in the URL
	got, err := d.FormatCloneURL(base.MigrateOptions{AuthToken: "sometoken"}, "https://bitbucket.example.com/scm/PROJ/myrepo.git")
	require.NoError(t, err)
	assert.Equal(t, "https://bitbucket.example.com/scm/PROJ/myrepo.git", got)

	got, err = d.FormatCloneURL(base.MigrateOptions{AuthUsername: "jdoe", AuthToken: "sometoken"}, "https://bitbucket.example.com/scm/PROJ/myrepo.git")
	require.NoError(t, err)
	assert.Equal(t, "https://bitbucket.example.com/scm/PROJ/myrepo.git", got)

	// a pull mirror and LFS reuse the URL later, so it keeps the token
	got, err = d.FormatCloneURL(base.MigrateOptions{AuthToken: "sometoken", Mirror: true}, "https://bitbucket.example.com/scm/PROJ/myrepo.git")
	require.NoError(t, err)
	assert.Equal(t, "https://x-token-auth:sometoken@bitbucket.example.com/scm/PROJ/myrepo.git", got)

	got, err = d.FormatCloneURL(base.MigrateOptions{AuthUsername: "jdoe", AuthToken: "sometoken", LFS: true}, "https://bitbucket.example.com/scm/PROJ/myrepo.git")
	require.NoError(t, err)
	assert.Equal(t, "https://jdoe:sometoken@bitbucket.example.com/scm/PROJ/myrepo.git", got)

	got, err = d.FormatCloneURL(base.MigrateOptions{AuthUsername: "jdoe", AuthPassword: "secret"}, "https://bitbucket.example.com/scm/PROJ/myrepo.git")
	require.NoError(t, err)
	assert.Equal(t, "https://jdoe:secret@bitbucket.example.com/scm/PROJ/myrepo.git", got)

	got, err = d.FormatCloneURL(base.MigrateOptions{}, "https://bitbucket.example.com/scm/PROJ/myrepo.git")
	require.NoError(t, err)
	assert.Equal(t, "https://bitbucket.example.com/scm/PROJ/myrepo.git", got)
}

func TestBitbucketDataCenterDownloaderBlocksLocalhost(t *testing.T) {
	defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, false, func() { require.NoError(t, allowlist.Init()) })()

	factory := &BitbucketDataCenterDownloaderFactory{}
	downloader, err := factory.New(t.Context(), base.MigrateOptions{CloneAddr: "http://localhost/scm/PROJ/myrepo.git"})
	require.NoError(t, err)

	_, err = downloader.GetRepoInfo()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "can only call allowed HTTP servers")
}

// TestBitbucketDataCenterAuthorizationHeader pins the exact Authorization header sent to the REST API.
func TestBitbucketDataCenterAuthorizationHeader(t *testing.T) {
	t.Cleanup(test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) }))

	var gotAuthorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuthorization = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"slug":"test-repo","links":{"clone":[{"name":"http","href":"http://bitbucket.example.com/scm/migr/test-repo.git"}]}}`))
	}))
	t.Cleanup(server.Close)

	factory := &BitbucketDataCenterDownloaderFactory{}
	downloader, err := factory.New(t.Context(), base.MigrateOptions{
		CloneAddr: server.URL + "/scm/migr/test-repo.git",
		AuthToken: "sometoken",
	})
	require.NoError(t, err)

	_, err = downloader.GetRepoInfo()
	require.NoError(t, err)
	assert.Equal(t, "Bearer sometoken", gotAuthorization)
}

// newBitbucketDataCenterFixtureDownloader returns a downloader backed by the fixtures of testdata/bitbucketdc
func newBitbucketDataCenterFixtureDownloader(t *testing.T) (base.Downloader, string) {
	t.Cleanup(test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) }))

	liveURL := os.Getenv("BITBUCKET_DC_URL")
	token := os.Getenv("BITBUCKET_DC_TOKEN")
	liveMode := liveURL != "" && token != ""
	baseURL := "https://bitbucket.example.com"
	if liveMode {
		baseURL = liveURL
	}
	fixturePath := "./testdata/bitbucketdc/full_download"
	if !liveMode {
		if entries, err := os.ReadDir(fixturePath); err != nil || len(entries) == 0 {
			t.Skip("fixtures not recorded, set BITBUCKET_DC_URL and BITBUCKET_DC_TOKEN to record them")
		}
	}
	server := unittest.NewMockWebServer(t, baseURL, fixturePath, liveMode)
	t.Cleanup(server.Close)

	factory := &BitbucketDataCenterDownloaderFactory{}
	downloader, err := factory.New(t.Context(), base.MigrateOptions{
		CloneAddr: server.URL + "/scm/migr/test-repo.git",
		AuthToken: token,
	})
	require.NoError(t, err)
	return downloader, server.URL
}

func TestBitbucketDataCenterDownloadRepo(t *testing.T) {
	downloader, serverURL := newBitbucketDataCenterFixtureDownloader(t)

	assert.True(t, downloader.SupportCommentReplyTo())

	repo, err := downloader.GetRepoInfo()
	require.NoError(t, err)
	assert.Equal(t, "test-repo", repo.Name)
	assert.Equal(t, "migr", repo.Owner)
	assert.Equal(t, "main", repo.DefaultBranch)
	assert.True(t, repo.IsPrivate)
	assert.Equal(t, serverURL+"/scm/migr/test-repo.git", repo.CloneURL)
	assert.Equal(t, serverURL+"/projects/MIGR/repos/test-repo/browse", repo.OriginalURL)

	// Four pull requests fetched two by two, each page after the first starting one back: the pages overlap, and
	// the pull requests read twice are handed out once.
	var numbers []int64
	prs := map[int64]*base.PullRequest{}
	for page := 1; ; page++ {
		prPage, isEnd, err := downloader.GetPullRequests(page, 2)
		require.NoError(t, err)
		for _, pr := range prPage {
			numbers = append(numbers, pr.Number)
			prs[pr.Number] = pr
		}
		if isEnd {
			assert.Equal(t, 3, page)
			break
		}
	}
	assert.Equal(t, []int64{1, 2, 3, 4}, numbers)

	open := prs[1]
	assert.Equal(t, "First feature", open.Title)
	assert.Equal(t, "Description of First feature", open.Content)
	assert.Equal(t, "open", open.State)
	assert.False(t, open.Merged)
	assert.Nil(t, open.Closed)
	assert.Equal(t, "feature/one", open.Head.Ref)
	assert.Equal(t, "main", open.Base.Ref)
	assert.Len(t, open.Head.SHA, 40)
	assert.NotEmpty(t, open.PosterName)
	assert.Positive(t, open.PosterID)
	assert.False(t, open.IsForkPullRequest())
	assert.True(t, open.EnsuredSafe)

	merged := prs[2]
	assert.Equal(t, "Second feature", merged.Title)
	assert.Equal(t, "closed", merged.State)
	assert.True(t, merged.Merged)
	assert.NotNil(t, merged.MergedTime)
	assert.NotNil(t, merged.Closed)

	declined := prs[3]
	assert.Equal(t, "Third feature", declined.Title)
	assert.Equal(t, "closed", declined.State)
	assert.False(t, declined.Merged)
	assert.NotNil(t, declined.Closed)

	// General comments of the open pull request, in chronological order.
	comments, _, err := downloader.GetComments(open)
	require.NoError(t, err)
	require.Len(t, comments, 2)
	assert.Equal(t, int64(1), comments[0].IssueIndex)
	assert.Equal(t, "A general question", comments[0].Content)
	assert.Equal(t, "A general answer", comments[1].Content)
	assert.NotEqual(t, comments[0].PosterName, comments[1].PosterName)
	assert.LessOrEqual(t, comments[0].Created.UnixMilli(), comments[1].Created.UnixMilli())
	// The answer is a reply: it references its parent so the uploader links them.
	assert.Nil(t, comments[0].Meta)
	assert.Equal(t, comments[0].Index, comments[1].Meta["ReplyTo"])

	// Reviews of the open pull request:
	// an inline thread on lines 2-4
	// a comment on the old side of the diff
	// a "needs work"
	reviews, err := downloader.GetReviews(open)
	require.NoError(t, err)
	require.Len(t, reviews, 3)
	for _, review := range reviews {
		assert.NotEqual(t, base.ReviewStateApproved, review.State)
	}

	thread := reviews[0]
	assert.Equal(t, base.ReviewStateCommented, thread.State)
	require.Len(t, thread.Comments, 2)
	assert.Equal(t, "This block needs a rewrite", thread.Comments[0].Content)
	assert.Equal(t, "Rewritten in the next push", thread.Comments[1].Content)
	assert.Equal(t, "README.md", thread.Comments[0].TreePath)
	assert.Equal(t, 2, thread.Comments[0].Line)
	assert.Equal(t, int64(2), thread.Comments[0].ExtraLinesCount)
	assert.NotEmpty(t, thread.Comments[0].DiffHunk)
	assert.NotEqual(t, thread.Comments[0].PosterName, thread.Comments[1].PosterName)

	oldSide := reviews[1]
	assert.Equal(t, base.ReviewStateCommented, oldSide.State)
	require.Len(t, oldSide.Comments, 1)
	assert.Equal(t, "Why was this removed?", oldSide.Comments[0].Content)
	assert.Equal(t, "README.md", oldSide.Comments[0].TreePath)
	assert.Equal(t, -2, oldSide.Comments[0].Line)
	assert.Equal(t, int64(0), oldSide.Comments[0].ExtraLinesCount)

	needsWork := reviews[2]
	assert.Equal(t, base.ReviewStateChangesRequested, needsWork.State)
	assert.NotEmpty(t, needsWork.ReviewerName)
	assert.NotEqual(t, open.PosterName, needsWork.ReviewerName)

	// The merged and declined pull requests carry no discussion; the merge is a timeline entry.
	comments, _, err = downloader.GetComments(merged)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, issues_model.CommentTypeMergePull.String(), comments[0].CommentType)
	assert.Negative(t, comments[0].Index, "keyed apart from comment IDs")
	assert.NotEmpty(t, comments[0].PosterName)
	comments, _, err = downloader.GetComments(declined)
	require.NoError(t, err)
	require.Len(t, comments, 1)
	assert.Equal(t, issues_model.CommentTypeClose.String(), comments[0].CommentType)
	reviews, err = downloader.GetReviews(declined)
	require.NoError(t, err)
	assert.Empty(t, reviews)
}

// TestBitbucketDataCenterDownloadForkPullRequest replays the same fixtures and focuses on the
// pull request opened from a fork in the author's personal project
func TestBitbucketDataCenterDownloadForkPullRequest(t *testing.T) {
	downloader, _ := newBitbucketDataCenterFixtureDownloader(t)

	var prs []*base.PullRequest
	for page, isEnd := 1, false; !isEnd; page++ {
		var prPage []*base.PullRequest
		var err error
		prPage, isEnd, err = downloader.GetPullRequests(page, 2)
		require.NoError(t, err)
		prs = append(prs, prPage...)
	}

	var forkPR *base.PullRequest
	for _, pr := range prs {
		if pr.Number == 4 {
			forkPR = pr
		}
	}
	require.NotNil(t, forkPR)

	assert.Equal(t, "Fork feature", forkPR.Title)
	assert.Equal(t, "open", forkPR.State)
	assert.True(t, forkPR.IsForkPullRequest())
	assert.Equal(t, "feature/fork", forkPR.Head.Ref)
	assert.Equal(t, "test-repo", forkPR.Head.RepoName)
	assert.True(t, strings.HasPrefix(forkPR.Head.OwnerName, "~"))
	assert.Empty(t, forkPR.Head.CloneURL, "the head comes with the target's refs/pull-requests/4/from, not from the fork")
	assert.NotEmpty(t, forkPR.Head.SHA)
	assert.True(t, forkPR.EnsuredSafe)
}

// TestBitbucketDataCenterActivityDeduplication covers with a synthetic response the branch a
// recorded fixture cannot deterministically produce: a comment surfacing both as its own
// activity and nested in the snapshot of its thread must be kept once.
func TestBitbucketDataCenterActivityDeduplication(t *testing.T) {
	defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) })()

	mux := http.NewServeMux()
	mux.HandleFunc("/rest/api/1.0/projects/PROJ/repos/myrepo/pull-requests", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{
			"isLastPage": true,
			"values": [
				{
					"id": 1,
					"title": "A commented pull request",
					"state": "OPEN",
					"createdDate": 1704067200000,
					"updatedDate": 1704153600000,
					"fromRef": {
						"displayId": "fix",
						"latestCommit": "0123456789012345678901234567890123456789",
						"repository": {"slug": "myrepo", "project": {"key": "PROJ"}}
					},
					"toRef": {
						"displayId": "main",
						"latestCommit": "aaaa456789012345678901234567890123456789",
						"repository": {"slug": "myrepo", "project": {"key": "PROJ"}}
					},
					"author": {"user": {"id": 9, "name": "alice", "emailAddress": "alice@example.com"}}
				}
			]
		}`)
	})
	// The reply surfaces both nested in its thread and as its own newer activity.
	mux.HandleFunc("/rest/api/1.0/projects/PROJ/repos/myrepo/pull-requests/1/activities", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{
			"isLastPage": true,
			"values": [
				{
					"id": 102,
					"action": "COMMENTED",
					"commentAction": "ADDED",
					"createdDate": 1704260000000,
					"user": {"id": 7, "name": "bob"},
					"comment": {
						"id": 21,
						"text": "A reply",
						"author": {"id": 7, "name": "bob", "emailAddress": "bob@example.com"},
						"createdDate": 1704260000000,
						"updatedDate": 1704260000000
					}
				},
				{
					"id": 101,
					"action": "COMMENTED",
					"commentAction": "ADDED",
					"createdDate": 1704250000000,
					"user": {"id": 9, "name": "alice"},
					"comment": {
						"id": 20,
						"text": "A question",
						"author": {"id": 9, "name": "alice", "emailAddress": "alice@example.com"},
						"createdDate": 1704250000000,
						"updatedDate": 1704250000000,
						"comments": [
							{
								"id": 21,
								"text": "A reply",
								"author": {"id": 7, "name": "bob", "emailAddress": "bob@example.com"},
								"createdDate": 1704260000000,
								"updatedDate": 1704260000000
							}
						]
					}
				}
			]
		}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	factory := &BitbucketDataCenterDownloaderFactory{}
	downloader, err := factory.New(t.Context(), base.MigrateOptions{
		CloneAddr: server.URL + "/scm/PROJ/myrepo.git",
	})
	require.NoError(t, err)

	prs, isEnd, err := downloader.GetPullRequests(1, 10)
	require.NoError(t, err)
	assert.True(t, isEnd)
	require.Len(t, prs, 1)

	// The duplicated reply is kept once, chronologically after its parent.
	comments, _, err := downloader.GetComments(prs[0])
	require.NoError(t, err)
	require.Len(t, comments, 2)
	assert.Equal(t, "A question", comments[0].Content)
	assert.Equal(t, "A reply", comments[1].Content)
	assert.Equal(t, "bob", comments[1].PosterName)
	assert.Equal(t, comments[0].Index, comments[1].Meta["ReplyTo"])
}

func TestBitbucketDataCenterGetRepoInfoWithoutHTTPCloneLink(t *testing.T) {
	defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) })()

	// When HTTP(S) SCM hosting is disabled, the API only exposes the ssh clone link.
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/api/1.0/projects/PROJ/repos/myrepo", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{
			"slug": "myrepo",
			"links": {"clone": [{"href": "ssh://git@bitbucket.example.com:7999/PROJ/myrepo.git", "name": "ssh"}]}
		}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	factory := &BitbucketDataCenterDownloaderFactory{}
	downloader, err := factory.New(t.Context(), base.MigrateOptions{
		CloneAddr: server.URL + "/scm/PROJ/myrepo.git",
	})
	require.NoError(t, err)

	_, err = downloader.GetRepoInfo()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTP(S) SCM hosting")
}

// TestBitbucketDataCenterURLsFromServer: the clone and browse URLs come from the server the migration was started with,
// never from the hrefs of the API, and a fork's head is not fetched from the fork.
func TestBitbucketDataCenterURLsFromServer(t *testing.T) {
	t.Cleanup(test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) }))

	mux := http.NewServeMux()
	mux.HandleFunc("/ctx/rest/api/1.0/projects/proj/repos/myrepo", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"slug":"myrepo","links":{
			"clone":[{"name":"http","href":"file:///etc/passwd"},{"name":"ssh","href":"ssh://git@evil.example.com/x.git"}],
			"self":[{"href":"https://user:pw@evil.example.com/browse"}]}}`)
	})
	mux.HandleFunc("/ctx/rest/api/1.0/projects/proj/repos/myrepo/pull-requests", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"isLastPage":true,"values":[{"id":1,"state":"OPEN",
			"fromRef":{"displayId":"f","latestCommit":"1111111111111111111111111111111111111111","repository":{"slug":"myrepo","project":{"key":"~JDOE"},
				"links":{"clone":[{"name":"http","href":"http://evil.example.com/scm/x/y.git"}]}}},
			"toRef":{"displayId":"main","latestCommit":"2222222222222222222222222222222222222222","repository":{"slug":"myrepo","project":{"key":"PROJ"}}}},
			{"id":2,"state":"OPEN",
			"fromRef":{"displayId":"g","latestCommit":"1111111111111111111111111111111111111111","repository":{"slug":"my repo","project":{"key":"../x"}}},
			"toRef":{"displayId":"main","latestCommit":"2222222222222222222222222222222222222222","repository":{"slug":"myrepo","project":{"key":"PROJ"}}}}]}`)
	})
	mux.HandleFunc("/ctx/rest/api/1.0/projects/proj/repos/myrepo/pull-requests/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"isLastPage":true,"values":[]}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	downloader, err := (&BitbucketDataCenterDownloaderFactory{}).New(t.Context(), base.MigrateOptions{CloneAddr: server.URL + "/ctx/scm/proj/myrepo.git"})
	require.NoError(t, err)
	repo, err := downloader.GetRepoInfo()
	require.NoError(t, err)
	assert.Equal(t, server.URL+"/ctx/scm/proj/myrepo.git", repo.CloneURL)
	assert.Equal(t, server.URL+"/ctx/projects/PROJ/repos/myrepo/browse", repo.OriginalURL)

	prs, _, err := downloader.GetPullRequests(1, 10)
	require.NoError(t, err)
	require.Len(t, prs, 2)
	// a fork's head is never fetched from the fork: it comes with the target's refs/pull-requests/<id>/from
	assert.Empty(t, prs[0].Head.CloneURL)
	assert.Empty(t, prs[1].Head.CloneURL)
	assert.Equal(t, "~JDOE", prs[0].Head.OwnerName, "still a fork pull request")
}

// TestBitbucketDataCenterRedirects: the REST client follows a redirect only within the server's origin.
func TestBitbucketDataCenterRedirects(t *testing.T) {
	t.Cleanup(test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) }))
	t.Cleanup(test.MockVariableValueWithReset(&setting.Migrations.SkipTLSVerify, true, func() { require.NoError(t, allowlist.Init()) }))

	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"slug":"myrepo","links":{"clone":[{"name":"http","href":"x"}]}}`)
	}))
	defer other.Close()
	var tlsURL string
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rest/api/1.0/projects/proj/repos/same":
			http.Redirect(w, r, tlsURL+"/rest/api/1.0/projects/proj/repos/target", http.StatusFound)
		case "/rest/api/1.0/projects/proj/repos/target":
			_, _ = io.WriteString(w, `{"slug":"target","links":{"clone":[{"name":"http","href":"x"}]}}`)
		case "/rest/api/1.0/projects/proj/repos/elsewhere":
			http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
		case "/rest/api/1.0/projects/proj/repos/downgrade":
			http.Redirect(w, r, "http://"+r.Host+r.URL.Path, http.StatusFound)
		case "/rest/api/1.0/projects/proj/repos/loop":
			http.Redirect(w, r, r.URL.Path, http.StatusFound)
		}
	}))
	defer tlsServer.Close()
	tlsURL = tlsServer.URL

	for slug, ok := range map[string]bool{"same": true, "elsewhere": false, "downgrade": false, "loop": false} {
		downloader, err := (&BitbucketDataCenterDownloaderFactory{}).New(t.Context(), base.MigrateOptions{CloneAddr: tlsServer.URL + "/scm/proj/" + slug + ".git", AuthToken: "sometoken"})
		require.NoError(t, err)
		_, err = downloader.GetRepoInfo()
		if ok {
			require.NoError(t, err, slug)
		} else {
			require.Error(t, err, slug)
			if slug == "loop" {
				require.ErrorContains(t, err, "stopped after 10 redirects")
			} else {
				require.ErrorContains(t, err, "redirect off the Bitbucket server refused", slug)
			}
		}
	}
}

func TestBitbucketReconcileReviewers(t *testing.T) {
	approved := &base.Review{ReviewerID: 1, ReviewerName: "erin", State: base.ReviewStateApproved}
	reviewers := []bitbucketReviewer{
		{User: bitbucketUser{ID: 1, Name: "erin"}, Status: "UNAPPROVED"},  // approval reset without an activity
		{User: bitbucketUser{ID: 2, Name: "carol"}, Status: "NEEDS_WORK"}, // no activity for it
		{User: bitbucketUser{ID: 3, Name: "dave"}, Status: "UNAPPROVED"},
	}
	states := func(reviews []*base.Review) map[string][]string {
		m := map[string][]string{}
		for _, r := range reviews {
			m[r.ReviewerName] = append(m[r.ReviewerName], r.State)
		}
		return m
	}

	open := &bitbucketPRContext{reviews: []*base.Review{approved}}
	open.reconcileReviewers(1, reviewers, true, time.UnixMilli(1700000000000))
	assert.Equal(t, map[string][]string{
		"erin":  {base.ReviewStateRequestReview},
		"carol": {base.ReviewStateChangesRequested},
		"dave":  {base.ReviewStateRequestReview},
	}, states(open.reviews))

	closed := &bitbucketPRContext{reviews: []*base.Review{approved}}
	closed.reconcileReviewers(1, reviewers, false, time.UnixMilli(1700000000000))
	assert.Equal(t, map[string][]string{"carol": {base.ReviewStateChangesRequested}}, states(closed.reviews), "no review requests on a closed pull request")

	// an older approval doesn't survive when only the latest verdict was the request for changes
	history := &bitbucketPRContext{reviews: []*base.Review{
		approved,
		{ReviewerID: 1, ReviewerName: "erin", State: base.ReviewStateCommented},
		{ReviewerID: 1, ReviewerName: "erin", State: base.ReviewStateChangesRequested},
	}}
	history.reconcileReviewers(1, reviewers[:1], false, time.UnixMilli(1700000000000))
	assert.Equal(t, map[string][]string{"erin": {base.ReviewStateCommented}}, states(history.reviews))
}

func TestBitbucketRetryWait(t *testing.T) {
	for _, c := range []struct {
		retryAfter string
		attempt    int
		want       time.Duration
	}{
		{"", 0, time.Second},
		{"", 3, 8 * time.Second},
		{"", 30, bitbucketMaxRetryWait},
		{"garbage", 1, 2 * time.Second},
		{"0", 5, 0},
		{" 7 ", 0, 7 * time.Second},
		{"86400", 0, bitbucketMaxRetryWait},
		{"99999999999999999999", 0, bitbucketMaxRetryWait},
		{"-99999999999999999999", 0, time.Second},
		{"-3", 0, time.Second},
		{time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat), 0, 0},
		{time.Now().Add(time.Hour).UTC().Format(http.TimeFormat), 0, bitbucketMaxRetryWait},
	} {
		assert.Equal(t, c.want, bitbucketRetryWait(c.retryAfter, c.attempt), "Retry-After %q, attempt %d", c.retryAfter, c.attempt)
	}
}

// TestBitbucketDataCenterRetries: a request answered 429 or 503 is sent again after the wait the server asks for, a
// limited number of times, and the wait ends with the import's context.
func TestBitbucketDataCenterRetries(t *testing.T) {
	t.Cleanup(test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) }))
	defer test.MockVariableValue(&bitbucketRetryBase, time.Millisecond)()

	serve := func(t *testing.T, answers ...func(w http.ResponseWriter)) (*BitbucketDataCenterDownloader, *int) {
		requests := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			answer := answers[min(requests, len(answers)-1)]
			requests++
			answer(w)
		}))
		t.Cleanup(server.Close)
		downloader, err := (&BitbucketDataCenterDownloaderFactory{}).New(t.Context(), base.MigrateOptions{CloneAddr: server.URL + "/scm/migr/test-repo.git"})
		require.NoError(t, err)
		return downloader.(*BitbucketDataCenterDownloader), &requests
	}
	status := func(code int, retryAfter string) func(w http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.WriteHeader(code)
		}
	}
	ok := func(w http.ResponseWriter) { _, _ = io.WriteString(w, `{"slug": "test-repo"}`) }

	t.Run("waits and tries again", func(t *testing.T) {
		d, requests := serve(t, status(http.StatusTooManyRequests, "0"), status(http.StatusServiceUnavailable, ""), status(http.StatusTooManyRequests, "0"), ok)
		var got struct{ Slug string }
		require.NoError(t, d.callAPI("api/1.0/projects/MIGR/repos/test-repo", nil, &got))
		assert.Equal(t, "test-repo", got.Slug)
		assert.Equal(t, 4, *requests)
	})

	t.Run("gives up after the last try", func(t *testing.T) {
		d, requests := serve(t, status(http.StatusTooManyRequests, "0"))
		err := d.callAPI("api/1.0/projects/MIGR/repos/test-repo", nil, &struct{}{})
		require.ErrorContains(t, err, "unexpected status 429")
		assert.Equal(t, bitbucketMaxRetries+1, *requests)
	})

	t.Run("other errors are not tried again", func(t *testing.T) {
		d, requests := serve(t, status(http.StatusInternalServerError, "0"), ok)
		require.ErrorContains(t, d.callAPI("api/1.0/projects/MIGR/repos/test-repo", nil, &struct{}{}), "unexpected status 500")
		assert.Equal(t, 1, *requests)
	})

	t.Run("the wait ends with the context", func(t *testing.T) {
		d, requests := serve(t, status(http.StatusTooManyRequests, "60"), ok)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		d.ctx = ctx
		start := time.Now()
		require.ErrorIs(t, d.callAPI("api/1.0/projects/MIGR/repos/test-repo", nil, &struct{}{}), context.DeadlineExceeded)
		assert.Less(t, time.Since(start), 30*time.Second)
		assert.Equal(t, 1, *requests)
	})
}

func TestBitbucketDataCenterRequestRate(t *testing.T) {
	t.Cleanup(test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) }))
	defer test.MockVariableValue(&bitbucketRetryBase, time.Millisecond)()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()
	newDownloader := func(ctx context.Context) *BitbucketDataCenterDownloader {
		d, err := (&BitbucketDataCenterDownloaderFactory{}).New(ctx, base.MigrateOptions{CloneAddr: server.URL + "/scm/migr/test-repo.git"})
		require.NoError(t, err)
		return d.(*BitbucketDataCenterDownloader)
	}

	t.Run("every downloader of a run shares one bucket, retries included", func(t *testing.T) {
		ctx := withBitbucketLimiter(t.Context(), 20)
		a, b := newDownloader(ctx), newDownloader(ctx)
		start := time.Now()
		for range 3 {
			require.NoError(t, a.callAPI("api/1.0/projects", nil, &struct{}{}))
			require.NoError(t, b.callAPI("api/1.0/projects", nil, &struct{}{}))
		}
		// 7 requests (the first one answered 429) at 20 per second: the last one at least 300 ms after the first
		assert.EqualValues(t, 7, requests.Load())
		assert.GreaterOrEqual(t, time.Since(start), 300*time.Millisecond)
	})

	t.Run("a wait ends with the context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(withBitbucketLimiter(t.Context(), 0.001))
		d := newDownloader(ctx)
		require.NoError(t, d.callAPI("api/1.0/projects", nil, &struct{}{}), "the first token is there")
		cancel()
		start := time.Now()
		require.ErrorIs(t, d.callAPI("api/1.0/projects", nil, &struct{}{}), context.Canceled)
		assert.Less(t, time.Since(start), 5*time.Second)
	})

	t.Run("no limiter outside an import", func(t *testing.T) {
		assert.Nil(t, newDownloader(t.Context()).limiter)
	})
}

func TestBitbucketReconcileReviewersCommit(t *testing.T) {
	p := &bitbucketPRContext{reviews: []*base.Review{
		{ReviewerID: 1, ReviewerName: "erin", State: base.ReviewStateApproved},
		{ReviewerID: 1, ReviewerName: "erin", State: base.ReviewStateCommented},
	}}
	p.reconcileReviewers(1, []bitbucketReviewer{
		{User: bitbucketUser{ID: 1, Name: "erin"}, Status: "APPROVED", LastReviewedCommit: "1111111111111111111111111111111111111111"},
		{User: bitbucketUser{ID: 2, Name: "carol"}, Status: "NEEDS_WORK", LastReviewedCommit: "2222222222222222222222222222222222222222"},
		{User: bitbucketUser{ID: 3, Name: "dave"}, Status: "UNAPPROVED", LastReviewedCommit: "3333333333333333333333333333333333333333"},
	}, true, time.UnixMilli(1700000000000))
	commits := map[string]string{}
	for _, r := range p.reviews {
		commits[r.ReviewerName+" "+r.State] = r.CommitID
	}
	assert.Equal(t, map[string]string{
		"erin APPROVED":           "1111111111111111111111111111111111111111",
		"erin COMMENTED":          "",
		"carol CHANGES_REQUESTED": "2222222222222222222222222222222222222222",
		"dave REQUEST_REVIEW":     "",
	}, commits, "only a verdict keeps the reviewed commit")
}

func TestBitbucketDeltaDigests(t *testing.T) {
	pr := bitbucketPullRequest{ID: 1, Title: "T", Description: "D", State: "OPEN"}
	same := pr
	assert.Equal(t, bitbucketPullSource(pr), bitbucketPullSource(same))
	for _, change := range []func(*bitbucketPullRequest){
		func(p *bitbucketPullRequest) { p.Title = "T2" },
		func(p *bitbucketPullRequest) { p.Description = "D2" },
		func(p *bitbucketPullRequest) { p.State = "MERGED" },
		func(p *bitbucketPullRequest) { p.Draft = true },
		func(p *bitbucketPullRequest) { p.FromRef.LatestCommit = "abc" },
	} {
		changed := pr
		change(&changed)
		assert.NotEqual(t, bitbucketPullSource(pr), bitbucketPullSource(changed))
	}
	assert.NotEqual(t, bitbucketDigest("ab", "c"), bitbucketDigest("a", "bc"), "parts are length-prefixed")
	assert.NotEqual(t, bitbucketCommentDigest("x", ""), bitbucketCommentDigest("x", base.TaskOpen))
	assert.Equal(t, bitbucketApproved, bitbucketReviewerState("APPROVED"))
	assert.Equal(t, bitbucketNeedsWork, bitbucketReviewerState("NEEDS_WORK"))
	assert.Equal(t, bitbucketUnapproved, bitbucketReviewerState("UNAPPROVED"))
	assert.Equal(t, bitbucketUnapproved, bitbucketReviewerState("SOMETHING_NEW"))
}

// TestBitbucketPullCursorFromListing: the pull request cursor of an import is the server's Date of its first listing
// page, less bitbucketCursorMargin, whatever updatedDate the pull requests have; a later page doesn't move it.
func TestBitbucketPullCursorFromListing(t *testing.T) {
	defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) })()
	listed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var page atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/api/1.0/projects/PROJ/repos/myrepo/pull-requests", func(w http.ResponseWriter, r *http.Request) {
		n := page.Add(1)
		w.Header().Set("Date", listed.Add(time.Duration(n)*time.Hour).Format(http.TimeFormat))
		if n == 1 {
			_, _ = io.WriteString(w, `{"isLastPage":false,"nextPageStart":1,"values":[{"id":1,"state":"OPEN","updatedDate":9999999999999,
				"fromRef":{"displayId":"f","latestCommit":"1111111111111111111111111111111111111111","repository":{"slug":"myrepo","project":{"key":"PROJ"}}},
				"toRef":{"displayId":"main","latestCommit":"2222222222222222222222222222222222222222","repository":{"slug":"myrepo","project":{"key":"PROJ"}}}}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"isLastPage":true,"values":[]}`)
	})
	mux.HandleFunc("/rest/api/1.0/projects/PROJ/repos/myrepo/pull-requests/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"isLastPage":true,"values":[]}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	resume := &bitbucketResume{ctx: t.Context(), cursor: &repo_model.BitbucketImportCursor{}}
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	d := newBitbucketDataCenterDownloader(withBitbucketResume(t.Context(), resume), u, "PROJ", "myrepo", "")
	prs, last, err := d.GetPullRequests(1, 1)
	require.NoError(t, err)
	require.Len(t, prs, 1)
	require.False(t, last)
	_, last, err = d.GetPullRequests(2, 1)
	require.NoError(t, err)
	require.True(t, last)
	assert.Equal(t, listed.Add(time.Hour-bitbucketCursorMargin).UnixMilli(), resume.listed)

	assert.Equal(t, listed.Add(-time.Minute).UnixMilli(), bitbucketListedSince(listed))
	assert.InDelta(t, time.Now().Add(-time.Minute).UnixMilli(), bitbucketListedSince(time.Time{}), float64(time.Minute.Milliseconds()), "the local time without a Date")
}
