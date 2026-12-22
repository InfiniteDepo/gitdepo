// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Optimistic locking (#654): a change that names an outdated version of a pull request is refused with 409 and
// changes nothing; a change without a version still goes through.
func TestPullRequestVersionConflict(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	session := loginUser(t, "user2")
	token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
	const url = "/api/v1/repos/user2/repo1/pulls/3"

	get := func(t *testing.T) *api.PullRequest {
		t.Helper()
		pr := new(api.PullRequest)
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", url).AddTokenAuth(token), http.StatusOK), pr)
		return pr
	}
	ptr := func(v int64) *int64 { return &v }

	t.Run("API edit", func(t *testing.T) {
		v := get(t).Version
		req := NewRequestWithJSON(t, "PATCH", url, &api.EditPullRequestOption{Title: "first title", Version: ptr(v)}).AddTokenAuth(token)
		edited := new(api.PullRequest)
		DecodeJSON(t, MakeRequest(t, req, http.StatusCreated), edited)
		assert.Equal(t, "first title", edited.Title)
		assert.Greater(t, edited.Version, v)

		// a second client still holding v
		req = NewRequestWithJSON(t, "PATCH", url, &api.EditPullRequestOption{Title: "second title", Version: ptr(v)}).AddTokenAuth(token)
		MakeRequest(t, req, http.StatusConflict)
		assert.Equal(t, "first title", get(t).Title)
		assert.Equal(t, edited.Version, get(t).Version, "a refused request doesn't move the version")

		// without a version, nothing is checked
		req = NewRequestWithJSON(t, "PATCH", url, &api.EditPullRequestOption{Title: "third title"}).AddTokenAuth(token)
		MakeRequest(t, req, http.StatusCreated)
		after := get(t)
		assert.Equal(t, "third title", after.Title)
		assert.Greater(t, after.Version, edited.Version, "a change without a version still moves it on")

		state := "closed"
		req = NewRequestWithJSON(t, "PATCH", url, &api.EditPullRequestOption{State: &state, Version: ptr(edited.Version)}).AddTokenAuth(token)
		MakeRequest(t, req, http.StatusConflict)
		assert.Equal(t, api.StateOpen, get(t).State)
	})

	t.Run("API reviewers", func(t *testing.T) {
		before := get(t)
		v, n := before.Version, len(before.RequestedReviewers)
		req := NewRequestWithJSON(t, "POST", url+"/requested_reviewers", &api.PullReviewRequestOptions{Reviewers: []string{"user8"}, Version: ptr(v - 1)}).AddTokenAuth(token)
		MakeRequest(t, req, http.StatusConflict)
		assert.Len(t, get(t).RequestedReviewers, n)

		req = NewRequestWithJSON(t, "POST", url+"/requested_reviewers", &api.PullReviewRequestOptions{Reviewers: []string{"user8"}, Version: ptr(v)}).AddTokenAuth(token)
		MakeRequest(t, req, http.StatusCreated)
		after := get(t)
		assert.Len(t, after.RequestedReviewers, n+1)
		assert.Greater(t, after.Version, v)

		req = NewRequestWithJSON(t, "DELETE", url+"/requested_reviewers", &api.PullReviewRequestOptions{Reviewers: []string{"user8"}, Version: ptr(v)}).AddTokenAuth(token)
		MakeRequest(t, req, http.StatusConflict)
		assert.Len(t, get(t).RequestedReviewers, n+1)
	})

	t.Run("web edit form", func(t *testing.T) {
		v := get(t).Version
		req := NewRequestWithValues(t, "POST", "/user2/repo1/issues/3/title", map[string]string{"title": "web title", "version": strconv.FormatInt(v, 10)})
		var answer struct {
			Title   string `json:"title"`
			Version int64  `json:"version"`
		}
		DecodeJSON(t, session.MakeRequest(t, req, http.StatusOK), &answer)
		assert.Equal(t, "web title", answer.Title)
		assert.Equal(t, get(t).Version, answer.Version, "the answer carries the version for the next change")

		req = NewRequestWithValues(t, "POST", "/user2/repo1/issues/3/title", map[string]string{"title": "stale title", "version": strconv.FormatInt(v, 10)})
		resp := session.MakeRequest(t, req, http.StatusConflict)
		assert.Contains(t, resp.Body.String(), "changed by someone else")
		assert.Equal(t, "web title", get(t).Title)

		req = NewRequestWithValues(t, "POST", "/user2/repo1/pull/3/target_branch", map[string]string{"target_branch": "branch2", "version": strconv.FormatInt(v, 10)})
		session.MakeRequest(t, req, http.StatusConflict)
		assert.Equal(t, "master", get(t).Base.Name)

		// the page holds the version for the edit form
		doc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/pulls/3"), http.StatusOK).Body)
		assert.Equal(t, strconv.FormatInt(answer.Version, 10), doc.Find("#issue-title-editor").AttrOr("data-version", ""))
		// an issue has none
		doc = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/issues/1"), http.StatusOK).Body)
		_, has := doc.Find("#issue-title-editor").Attr("data-version")
		assert.False(t, has)
	})
	t.Run("a refused change gives its version back", func(t *testing.T) {
		require.NoError(t, git_model.UpsertPushRule(db.DefaultContext, &git_model.PushRule{RepoID: 1, PRTitleBannedRegex: "forbidden"}))
		defer func() {
			require.NoError(t, git_model.UpsertPushRule(db.DefaultContext, &git_model.PushRule{RepoID: 1}))
		}()

		v := get(t).Version
		req := NewRequestWithJSON(t, "PATCH", url, &api.EditPullRequestOption{Title: "a forbidden title", Version: ptr(v)}).AddTokenAuth(token)
		MakeRequest(t, req, http.StatusUnprocessableEntity)
		assert.Equal(t, v, get(t).Version)
		req = NewRequestWithJSON(t, "PATCH", url, &api.EditPullRequestOption{Title: "an allowed title", Version: ptr(v)}).AddTokenAuth(token)
		MakeRequest(t, req, http.StatusCreated)

		v = get(t).Version
		req = NewRequestWithValues(t, "POST", "/user2/repo1/issues/3/title", map[string]string{"title": "forbidden on the web", "version": strconv.FormatInt(v, 10)})
		session.MakeRequest(t, req, http.StatusBadRequest)
		assert.Equal(t, v, get(t).Version)
		req = NewRequestWithValues(t, "POST", "/user2/repo1/issues/3/title", map[string]string{"title": "allowed on the web", "version": strconv.FormatInt(v, 10)})
		session.MakeRequest(t, req, http.StatusOK)
		assert.Equal(t, "allowed on the web", get(t).Title)

		// a refused retarget too: the title breaks the title rule of the new target
		require.NoError(t, git_model.UpsertPushRule(db.DefaultContext, &git_model.PushRule{RepoID: 1, PRTitleBannedRegex: "web", PRTitleBranches: "branch2"}))
		v = get(t).Version
		req = NewRequestWithValues(t, "POST", "/user2/repo1/pull/3/target_branch", map[string]string{"target_branch": "branch2", "version": strconv.FormatInt(v, 10)})
		session.MakeRequest(t, req, http.StatusBadRequest)
		assert.Equal(t, v, get(t).Version)
		assert.Equal(t, "master", get(t).Base.Name)
	})

	t.Run("cheap refusals come before the version", func(t *testing.T) {
		require.NoError(t, git_model.UpsertPushRule(db.DefaultContext, &git_model.PushRule{RepoID: 1, PRTitleBannedRegex: "forbidden"}))
		defer func() {
			require.NoError(t, git_model.UpsertPushRule(db.DefaultContext, &git_model.PushRule{RepoID: 1}))
		}()
		// with an outdated version, the title rule still answers, so the check ran before the claim
		stale := strconv.FormatInt(get(t).Version-1, 10)
		req := NewRequestWithValues(t, "POST", "/user2/repo1/issues/3/title", map[string]string{"title": "forbidden again", "version": stale})
		resp := session.MakeRequest(t, req, http.StatusBadRequest)
		assert.NotContains(t, resp.Body.String(), "changed by someone else")
		v := get(t).Version
		req = NewRequestWithJSON(t, "PATCH", url, &api.EditPullRequestOption{Title: "forbidden in the API", Version: ptr(v - 1)}).AddTokenAuth(token)
		MakeRequest(t, req, http.StatusUnprocessableEntity)
		assert.Equal(t, v, get(t).Version)

		// a closed pull request can't be retargeted: refused before the claim, the version untouched
		closed := "closed"
		MakeRequest(t, NewRequestWithJSON(t, "PATCH", url, &api.EditPullRequestOption{State: &closed}).AddTokenAuth(token), http.StatusCreated)
		v = get(t).Version
		for _, version := range []int64{v, v - 1} {
			req = NewRequestWithValues(t, "POST", "/user2/repo1/pull/3/target_branch", map[string]string{"target_branch": "branch2", "version": strconv.FormatInt(version, 10)})
			resp = session.MakeRequest(t, req, http.StatusConflict)
			assert.NotContains(t, resp.Body.String(), "changed by someone else")
			assert.Contains(t, resp.Body.String(), "closed")
			assert.Equal(t, v, get(t).Version)
		}
		open := "open"
		MakeRequest(t, NewRequestWithJSON(t, "PATCH", url, &api.EditPullRequestOption{State: &open}).AddTokenAuth(token), http.StatusCreated)
	})

	t.Run("a description edit gives the next version", func(t *testing.T) {
		pr := get(t)
		issue := unittest.AssertExistsAndLoadBean(t, &issues_model.Issue{ID: 3})
		req := NewRequestWithValues(t, "POST", "/user2/repo1/issues/3/content", map[string]string{
			"content": "a new description", "context": "/user2/repo1", "content_version": strconv.Itoa(issue.ContentVersion),
		})
		var answer struct {
			Version int64 `json:"version"`
		}
		DecodeJSON(t, session.MakeRequest(t, req, http.StatusOK), &answer)
		assert.Greater(t, answer.Version, pr.Version)

		req = NewRequestWithValues(t, "POST", "/user2/repo1/issues/3/title", map[string]string{"title": "after the description", "version": strconv.FormatInt(answer.Version, 10)})
		session.MakeRequest(t, req, http.StatusOK)
	})
}

// An outdated code comment shows the code it was made on in the Files tab, and a bot's comment has the bot badge.
func TestPullFilesOutdatedCommentAndBotBadge(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	session := loginUser(t, "user1")

	doc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/pulls/3/files/reviews/new_comment"), http.StatusOK).Body)
	req := NewRequestWithValues(t, "POST", "/user2/repo1/pulls/3/files/reviews/comments", map[string]string{
		"origin":           doc.GetInputValueByName("origin"),
		"latest_commit_id": doc.GetInputValueByName("latest_commit_id"),
		"side":             "proposed",
		"line":             "1",
		"path":             "iso-8859-1.txt",
		"diff_start_cid":   doc.GetInputValueByName("diff_start_cid"),
		"diff_end_cid":     doc.GetInputValueByName("diff_end_cid"),
		"diff_base_cid":    doc.GetInputValueByName("diff_base_cid"),
		"content":          "a comment on the first line",
		"single_review":    "true",
	})
	session.MakeRequest(t, req, http.StatusOK)
	comment := unittest.AssertExistsAndLoadBean(t, &issues_model.Comment{IssueID: 3, Content: "a comment on the first line"})
	require.NotEmpty(t, comment.Patch)

	files := func(t *testing.T) *HTMLDoc {
		t.Helper()
		return NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/pulls/3/files?show-outdated=true"), http.StatusOK).Body)
	}
	holder := "#code-comments-" + strconv.FormatInt(comment.ID, 10)

	doc = files(t)
	assert.Equal(t, 1, doc.Find(holder).Length())
	assert.Zero(t, doc.Find(holder+" .outdated-diff").Length(), "a current comment sits on its own line")
	assert.Zero(t, doc.Find(holder+" .ui.basic.label:contains('bot')").Length())

	require.NoError(t, issues_model.UpdateCommentInvalidate(t.Context(), &issues_model.Comment{ID: comment.ID, Invalidated: true}))
	_, err := db.GetEngine(t.Context()).Exec("UPDATE `user` SET type = ? WHERE id = ?", user_model.UserTypeBot, 1)
	require.NoError(t, err)

	doc = files(t)
	outdated := doc.Find(holder + " .outdated-diff")
	require.Equal(t, 1, outdated.Length(), "an outdated comment shows its original code")
	assert.Positive(t, outdated.Find("tr[data-line-type]").Length())
	assert.Zero(t, outdated.Find(".add-code-comment, .code-expander-button").Length(), "no buttons in code that is gone")
	assert.Equal(t, 1, doc.Find(holder+" .ui.basic.label:contains('bot')").Length(), "a bot's comment has the badge")
}

// The branch rule option that counts only approvals from humans: the API field and the web form.
func TestIgnoreBotApprovalsSettings(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	session := loginUser(t, "user2")
	token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
	const url = "/api/v1/repos/user2/repo1/branch_protections"

	MakeRequest(t, NewRequestWithJSON(t, "POST", url, &api.CreateBranchProtectionOption{RuleName: "bots", IgnoreBotApprovals: true}).AddTokenAuth(token), http.StatusCreated)
	get := func() bool {
		var bp api.BranchProtection
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", url+"/bots").AddTokenAuth(token), http.StatusOK), &bp)
		return bp.IgnoreBotApprovals
	}
	assert.True(t, get())
	off := false
	MakeRequest(t, NewRequestWithJSON(t, "PATCH", url+"/bots", &api.EditBranchProtectionOption{IgnoreBotApprovals: &off}).AddTokenAuth(token), http.StatusOK)
	assert.False(t, get())
	MakeRequest(t, NewRequestWithJSON(t, "PATCH", url+"/bots", &api.EditBranchProtectionOption{}).AddTokenAuth(token), http.StatusOK)
	assert.False(t, get(), "an absent field keeps the value")

	page := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/settings/branches/edit?rule_name=bots"), http.StatusOK).Body)
	assert.Equal(t, 1, page.Find(`input#ignore_bot_approvals[name="ignore_bot_approvals"]`).Length())
	ruleID, _ := page.Find(`input[name="rule_id"]`).Attr("value")
	session.MakeRequest(t, NewRequestWithValues(t, "POST", "/user2/repo1/settings/branches/edit", map[string]string{
		"rule_id": ruleID, "rule_name": "bots", "ignore_bot_approvals": "on",
	}), http.StatusSeeOther)
	assert.True(t, get())

	// a bot's approval on a pull request into a branch of such a rule is shown as not counting
	testEditFileToNewBranch(t, session, "user2", "repo1", "master", "bot-approved", "README.md", "Hello, World\n(bot)\n")
	elem := strings.Split(test.RedirectURL(testPullCreate(t, session, "user2", "repo1", true, "master", "bot-approved", "Approved by a bot")), "/")
	note := func() string {
		doc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/pulls/"+elem[4]), http.StatusOK).Body)
		return doc.Find(".uncounted-approval").Text()
	}
	_, err := db.GetEngine(t.Context()).Exec("UPDATE `user` SET type = ? WHERE id = ?", user_model.UserTypeBot, 4)
	require.NoError(t, err)
	index, err := strconv.ParseInt(elem[4], 10, 64)
	require.NoError(t, err)
	pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: 1, Index: index})
	require.NoError(t, pr.LoadIssue(t.Context()))
	_, err = issues_model.CreateReview(t.Context(), issues_model.CreateReviewOptions{Issue: pr.Issue, Reviewer: &user_model.User{ID: 4}, Type: issues_model.ReviewTypeApprove, Official: true})
	require.NoError(t, err)
	MakeRequest(t, NewRequestWithJSON(t, "POST", url, &api.CreateBranchProtectionOption{RuleName: "master", RequiredApprovals: 1}).AddTokenAuth(token), http.StatusCreated)
	assert.NotContains(t, note(), "user4")
	on := true
	MakeRequest(t, NewRequestWithJSON(t, "PATCH", url+"/master", &api.EditBranchProtectionOption{IgnoreBotApprovals: &on}).AddTokenAuth(token), http.StatusOK)
	assert.Contains(t, note(), "user4")

	// a bot that then asks for changes no longer approves
	bot := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
	require.NoError(t, pr.Issue.LoadRepo(t.Context()))
	_, _, err = issues_model.SubmitReview(t.Context(), bot, pr.Issue, issues_model.ReviewTypeReject, "needs work", "", "", false, nil)
	require.NoError(t, err)
	assert.NotContains(t, note(), "user4")
}
