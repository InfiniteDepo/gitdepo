// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	actions_model "forgejo.org/models/actions"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/perm"
	pull_model "forgejo.org/models/pull"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	unit_model "forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	actions_module "forgejo.org/modules/actions"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/ratelimit"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	actions_service "forgejo.org/services/actions"
	app_context "forgejo.org/services/context"
	"forgejo.org/services/externalsecret/externalsecrettest"
	pull_service "forgejo.org/services/pull"
	release_service "forgejo.org/services/release"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hardeningReviewRuns returns the runs of review events in repo, oldest first.
func hardeningReviewRuns(t *testing.T, repo *repo_model.Repository) []*actions_model.ActionRun {
	t.Helper()
	var runs []*actions_model.ActionRun
	require.NoError(t, db.GetEngine(t.Context()).Where("repo_id = ?", repo.ID).
		In("trigger_event", actions_module.GithubEventPullRequestReview, actions_module.GithubEventPullRequestReviewComment).
		OrderBy("id").Find(&runs))
	return runs
}

// hardeningWaitPullHead waits until the pull ref of pr is at sha.
func hardeningWaitPullHead(t *testing.T, pr *issues_model.PullRequest, sha string) {
	t.Helper()
	require.Eventually(t, func() bool {
		head, err := git.GetFullCommitID(db.DefaultContext, pr.BaseRepo.RepoPath(), pr.GetGitRefName())
		return err == nil && head == sha
	}, 30*time.Second, 100*time.Millisecond)
}

// A review's commit must belong to the pull request, and the run of a review executes the pull request's head.
func TestActionsHardeningReviewCommit(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		user4 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
		repo := actionsTrustTestCreateBaseRepo(t, user2)
		actionsTrustTestModifyRepo(t, user2, repo, ".forgejo/workflows/review.yml", "main", "main", `
on: pull_request_review
jobs:
  test:
    runs-on: docker
    steps:
      - run: echo reviewed
`)

		// a pull request of the repository's own branch, with two commits
		first := actionsTrustTestModifyRepo(t, user2, repo, "own-1.txt", "main", "feature", "one").Commit.SHA
		own := &issues_model.PullRequest{
			HeadRepoID: repo.ID, BaseRepoID: repo.ID, HeadBranch: "feature", BaseBranch: "main",
			HeadRepo: repo, BaseRepo: repo, Type: issues_model.PullRequestGitea,
		}
		require.NoError(t, pull_service.NewPullRequest(git.DefaultContext, repo,
			&issues_model.Issue{RepoID: repo.ID, Title: "own branch", PosterID: user2.ID, Poster: user2, IsPull: true}, nil, nil, own, nil))
		head := actionsTrustTestModifyRepo(t, user2, repo, "own-2.txt", "feature", "feature", "two").Commit.SHA
		hardeningWaitPullHead(t, own, head)

		// and one from a fork
		_, fork, forkFiles := actionsTrustTestCreatePullRequestFromForkedRepo(t, user2, repo, user4)
		foreign := forkFiles.Commit.SHA
		hardeningWaitPullHead(t, fork, foreign)

		session := loginUser(t, user2.Name)
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
		apiLink := fmt.Sprintf("%s/pulls/%d/reviews", repo.APIURL(), own.Index)
		webLink := fmt.Sprintf("%s/pulls/%d/files/reviews", repo.Link(), own.Index)
		reviews := func() int {
			return unittest.GetCount(t, &issues_model.Review{IssueID: own.IssueID})
		}

		for _, commit := range []string{foreign, fork.GetGitRefName()} {
			t.Run("API refuses a commit of another pull request", func(t *testing.T) {
				for _, event := range []string{"COMMENT", "APPROVED", "PENDING"} {
					MakeRequest(t, NewRequestWithJSON(t, "POST", apiLink, map[string]any{
						"event": event, "body": "looks fine", "commit_id": commit,
						"comments": []map[string]any{{"path": "own-1.txt", "body": "a line", "new_position": 1}},
					}).AddTokenAuth(token), http.StatusUnprocessableEntity)
				}
				assert.Zero(t, reviews())
				assert.Zero(t, unittest.GetCount(t, &issues_model.Comment{IssueID: own.IssueID, Type: issues_model.CommentTypeCode}))
				assert.Empty(t, hardeningReviewRuns(t, repo))
			})

			t.Run("web refuses a commit of another pull request", func(t *testing.T) {
				session.MakeRequest(t, NewRequestWithValues(t, "POST", webLink+"/submit", map[string]string{
					"commit_id": commit, "content": "looks fine", "type": "comment",
				}), http.StatusOK)
				flash := session.GetCookie(app_context.CookieNameFlash)
				require.NotNil(t, flash)
				assert.Contains(t, flash.Value, "error")
				session.SetCookie(&http.Cookie{Name: app_context.CookieNameFlash, Value: "", MaxAge: -1})

				// a single comment is a review of its own
				resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", webLink+"/comments", map[string]string{
					"origin": "diff", "latest_commit_id": commit, "side": "proposed", "line": "1", "path": "own-1.txt",
					"content": "a line", "single_review": "true",
				}), http.StatusBadRequest)
				assert.NotContains(t, resp.Body.String(), foreign)

				assert.Zero(t, reviews())
				assert.Zero(t, unittest.GetCount(t, &issues_model.Comment{IssueID: own.IssueID, Type: issues_model.CommentTypeCode}))
				assert.Empty(t, hardeningReviewRuns(t, repo))
			})
		}

		t.Run("a review of the head runs the head", func(t *testing.T) {
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiLink, map[string]any{
				"event": "COMMENT", "body": "the head", "commit_id": head,
			}).AddTokenAuth(token), http.StatusOK)
			session.MakeRequest(t, NewRequestWithValues(t, "POST", webLink+"/submit", map[string]string{
				"commit_id": head, "content": "the head again", "type": "comment",
			}), http.StatusOK)
			assert.Nil(t, session.GetCookie(app_context.CookieNameFlash))
			runs := hardeningReviewRuns(t, repo)
			require.Len(t, runs, 2)
			for _, run := range runs {
				assert.Equal(t, head, run.CommitSHA)
				assert.Equal(t, head, run.Ref)
			}
		})

		t.Run("a review of an earlier commit of the pull request runs the head", func(t *testing.T) {
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiLink, map[string]any{
				"event": "COMMENT", "body": "the first commit", "commit_id": first,
			}).AddTokenAuth(token), http.StatusOK)
			session.MakeRequest(t, NewRequestWithValues(t, "POST", webLink+"/submit", map[string]string{
				"commit_id": first, "content": "the first commit again", "type": "comment",
			}), http.StatusOK)
			unittest.AssertExistsAndLoadBean(t, &issues_model.Review{IssueID: own.IssueID, CommitID: first, Content: "the first commit"})
			runs := hardeningReviewRuns(t, repo)
			require.Len(t, runs, 4)
			for _, run := range runs {
				assert.Equal(t, head, run.CommitSHA)
				assert.Equal(t, head, run.Ref)
			}
		})

		t.Run("a review without a commit is one of the head", func(t *testing.T) {
			session.MakeRequest(t, NewRequestWithValues(t, "POST", webLink+"/submit", map[string]string{
				"content": "no commit named", "type": "comment",
			}), http.StatusOK)
			unittest.AssertExistsAndLoadBean(t, &issues_model.Review{IssueID: own.IssueID, CommitID: head, Content: "no commit named"})
		})

		t.Run("HEAD, an upper-case and a short commit ID are stored as the full ID", func(t *testing.T) {
			for content, commit := range map[string]string{"by HEAD": "HEAD", "in upper case": strings.ToUpper(head), "short head": head[:10]} {
				MakeRequest(t, NewRequestWithJSON(t, "POST", apiLink, map[string]any{
					"event": "COMMENT", "body": content, "commit_id": commit,
				}).AddTokenAuth(token), http.StatusOK)
				review := unittest.AssertExistsAndLoadBean(t, &issues_model.Review{IssueID: own.IssueID, Content: content})
				assert.Equal(t, head, review.CommitID)
				assert.False(t, review.Stale)
			}
			session.MakeRequest(t, NewRequestWithValues(t, "POST", webLink+"/submit", map[string]string{
				"commit_id": "HEAD", "content": "web by HEAD", "type": "comment",
			}), http.StatusOK)
			assert.Nil(t, session.GetCookie(app_context.CookieNameFlash))
			unittest.AssertExistsAndLoadBean(t, &issues_model.Review{IssueID: own.IssueID, CommitID: head, Content: "web by HEAD"})

			MakeRequest(t, NewRequestWithJSON(t, "POST", apiLink, map[string]any{
				"event": "COMMENT", "body": "short first", "commit_id": strings.ToUpper(first[:10]),
			}).AddTokenAuth(token), http.StatusOK)
			unittest.AssertExistsAndLoadBean(t, &issues_model.Review{IssueID: own.IssueID, CommitID: first, Content: "short first"})

			// a short ID of another pull request's commit is no more one of this pull request than the full one
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiLink, map[string]any{
				"event": "COMMENT", "body": "short foreign", "commit_id": foreign[:10],
			}).AddTokenAuth(token), http.StatusUnprocessableEntity)
		})

		t.Run("a check that can't finish asks to try again", func(t *testing.T) {
			defer test.MockVariableValue(&pull_service.ReviewCommitTimeout, time.Nanosecond)()
			before := reviews()
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", apiLink, map[string]any{
				"event": "COMMENT", "body": "no time", "commit_id": first,
			}).AddTokenAuth(token), http.StatusServiceUnavailable)
			assert.NotEmpty(t, resp.Header().Get("Retry-After"))
			session.MakeRequest(t, NewRequestWithValues(t, "POST", webLink+"/submit", map[string]string{
				"commit_id": first, "content": "no time", "type": "comment",
			}), http.StatusServiceUnavailable)
			assert.Equal(t, before, reviews())
		})
	})
}

// A new tag's target must be a branch, a tag, or a commit that a branch or tag of the repository contains.
func TestActionsHardeningTagTarget(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		user4 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
		repo := actionsTrustTestCreateBaseRepo(t, user2)
		forgery.EnableRepoUnits(t, repo, unit_model.TypeCode, unit_model.TypePullRequests, unit_model.TypeReleases)
		actionsTrustTestModifyRepo(t, user2, repo, "second.txt", "main", "main", "a second commit")
		_, fork, forkFiles := actionsTrustTestCreatePullRequestFromForkedRepo(t, user2, repo, user4)
		foreign := forkFiles.Commit.SHA
		hardeningWaitPullHead(t, fork, foreign)

		gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
		require.NoError(t, err)
		defer gitRepo.Close()
		old, _, err := git.NewCommand(t.Context(), "rev-list", "--max-parents=0", "main").RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
		require.NoError(t, err)
		old = strings.TrimSpace(old)
		tip, err := gitRepo.GetBranchCommitID("main")
		require.NoError(t, err)
		require.NotEqual(t, old, tip)
		require.NoError(t, gitRepo.CreateTag("base-tag", old))

		session := loginUser(t, user2.Name)
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
		// what a tag may be made from, and the commit it then names
		accepted := map[string]string{"main": tip, "base-tag": old, old: old}
		refused := []string{foreign, fork.GetGitRefName(), fmt.Sprintf("pull/%d/head", fork.Index)}
		n := 0
		name := func() string {
			n++
			return fmt.Sprintf("hardening-%d", n)
		}
		tagged := func(t *testing.T, tag, commit string) {
			t.Helper()
			got, err := gitRepo.GetTagCommitID(tag)
			require.NoError(t, err)
			assert.Equal(t, commit, got)
		}
		noTag := func(t *testing.T, tag string) {
			t.Helper()
			assert.False(t, gitRepo.IsTagExist(tag), "tag %s", tag)
		}
		flashError := func(t *testing.T) {
			t.Helper()
			flash := session.GetCookie(app_context.CookieNameFlash)
			require.NotNil(t, flash)
			assert.Contains(t, flash.Value, "error")
			session.SetCookie(&http.Cookie{Name: app_context.CookieNameFlash, Value: "", MaxAge: -1})
		}

		t.Run("API release", func(t *testing.T) {
			link := repo.APIURL() + "/releases"
			for _, target := range refused {
				tag := name()
				MakeRequest(t, NewRequestWithJSON(t, "POST", link, &api.CreateReleaseOption{TagName: tag, Target: target}).AddTokenAuth(token), http.StatusUnprocessableEntity)
				noTag(t, tag)
				unittest.AssertNotExistsBean(t, &repo_model.Release{RepoID: repo.ID, TagName: tag})
			}
			for target, commit := range accepted {
				tag := name()
				MakeRequest(t, NewRequestWithJSON(t, "POST", link, &api.CreateReleaseOption{TagName: tag, Target: target}).AddTokenAuth(token), http.StatusCreated)
				tagged(t, tag, commit)
			}
		})

		t.Run("API release, a draft that is published", func(t *testing.T) {
			tag := name()
			var draft api.Release
			DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/releases",
				&api.CreateReleaseOption{TagName: tag, Target: foreign, IsDraft: true}).AddTokenAuth(token), http.StatusCreated), &draft)
			published := false
			MakeRequest(t, NewRequestWithJSON(t, "PATCH", fmt.Sprintf("%s/releases/%d", repo.APIURL(), draft.ID),
				&api.EditReleaseOption{IsDraft: &published}).AddTokenAuth(token), http.StatusUnprocessableEntity)
			noTag(t, tag)
			assert.True(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Release{ID: draft.ID}).IsDraft)
		})

		t.Run("API tag", func(t *testing.T) {
			link := repo.APIURL() + "/tags"
			for _, target := range refused {
				tag := name()
				MakeRequest(t, NewRequestWithJSON(t, "POST", link, &api.CreateTagOption{TagName: tag, Target: target}).AddTokenAuth(token), http.StatusUnprocessableEntity)
				noTag(t, tag)
			}
			for target, commit := range accepted {
				tag := name()
				MakeRequest(t, NewRequestWithJSON(t, "POST", link, &api.CreateTagOption{TagName: tag, Target: target}).AddTokenAuth(token), http.StatusCreated)
				tagged(t, tag, commit)
			}
		})

		t.Run("web release", func(t *testing.T) {
			link := repo.Link() + "/releases/new"
			for _, target := range refused {
				tag := name()
				resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", link, map[string]string{"tag_name": tag, "tag_target": target, "title": tag}), http.StatusOK)
				assert.Contains(t, resp.Body.String(), "must be a branch, a tag")
				noTag(t, tag)
				unittest.AssertNotExistsBean(t, &repo_model.Release{RepoID: repo.ID, TagName: tag})
			}
			for target, commit := range accepted {
				tag := name()
				session.MakeRequest(t, NewRequestWithValues(t, "POST", link, map[string]string{"tag_name": tag, "tag_target": target, "title": tag}), http.StatusSeeOther)
				tagged(t, tag, commit)
			}
		})

		t.Run("web release, a draft that is published", func(t *testing.T) {
			tag := name()
			session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/releases/new",
				map[string]string{"tag_name": tag, "tag_target": foreign, "title": tag, "draft": "Save draft"}), http.StatusSeeOther)
			resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/releases/edit/"+tag, map[string]string{"title": tag}), http.StatusOK)
			assert.Contains(t, resp.Body.String(), "must be a branch, a tag")
			noTag(t, tag)
			assert.True(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Release{RepoID: repo.ID, TagName: tag}).IsDraft)
		})

		t.Run("web tag from the release form", func(t *testing.T) {
			link := repo.Link() + "/releases/new"
			for _, target := range refused {
				tag := name()
				session.MakeRequest(t, NewRequestWithValues(t, "POST", link, map[string]string{"tag_name": tag, "tag_target": target, "tag_only": "1"}), http.StatusSeeOther)
				flashError(t)
				noTag(t, tag)
			}
			for target, commit := range accepted {
				tag := name()
				session.MakeRequest(t, NewRequestWithValues(t, "POST", link, map[string]string{"tag_name": tag, "tag_target": target, "tag_only": "1"}), http.StatusSeeOther)
				tagged(t, tag, commit)
			}
		})

		t.Run("the target is checked outside a transaction, a branch or a tag by name without a search", func(t *testing.T) {
			searches, inTransaction := 0, false
			search := release_service.SearchTagTarget
			defer test.MockVariableValue(&release_service.SearchTagTarget, func(ctx context.Context, repoPath, commitID string) (string, error) {
				searches++
				inTransaction = inTransaction || db.InTransaction(ctx)
				return search(ctx, repoPath, commitID)
			})()
			create := func(target string) {
				MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/tags", &api.CreateTagOption{TagName: name(), Target: target}).AddTokenAuth(token), http.StatusCreated)
				MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/releases", &api.CreateReleaseOption{TagName: name(), Target: target}).AddTokenAuth(token), http.StatusCreated)
				tag := name()
				session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/releases/new", map[string]string{"tag_name": tag, "tag_target": target, "title": tag}), http.StatusSeeOther)
			}
			for _, target := range []string{"main", "refs/heads/main", "base-tag", "refs/tags/base-tag"} {
				create(target)
			}
			// the tag API resolves its target to a commit ID first, so it searches; the release routes don't
			assert.Equal(t, 4, searches)
			session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/releases/new", map[string]string{"tag_name": name(), "tag_target": "main", "tag_only": "1"}), http.StatusSeeOther)
			assert.Equal(t, 4, searches)
			create(old)
			assert.Equal(t, 7, searches)
			assert.False(t, inTransaction)
		})

		t.Run("a search that can't finish asks to try again", func(t *testing.T) {
			defer test.MockVariableValue(&release_service.SearchTagTarget, func(context.Context, string, string) (string, error) {
				return "", context.DeadlineExceeded
			})()
			for _, target := range []string{old, foreign} {
				tag := name()
				resp := MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/tags", &api.CreateTagOption{TagName: tag, Target: target}).AddTokenAuth(token), http.StatusServiceUnavailable)
				assert.NotEmpty(t, resp.Header().Get("Retry-After"))
				noTag(t, tag)
				tag = name()
				MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/releases", &api.CreateReleaseOption{TagName: tag, Target: target}).AddTokenAuth(token), http.StatusServiceUnavailable)
				noTag(t, tag)
				tag = name()
				session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/releases/new", map[string]string{"tag_name": tag, "tag_target": target, "title": tag}), http.StatusServiceUnavailable)
				noTag(t, tag)
				tag = name()
				session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/branches/_new/commit/"+target, map[string]string{"new_branch_name": tag, "create_tag": "true"}), http.StatusServiceUnavailable)
				noTag(t, tag)
			}
		})

		t.Run("creating tags and releases is heavy work", func(t *testing.T) {
			var edited api.Release
			DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/releases", &api.CreateReleaseOption{TagName: name(), Target: "main"}).AddTokenAuth(token), http.StatusCreated), &edited)
			mockRateLimit(t, map[string]setting.RateLimitClass{
				ratelimit.Heavy: {AuthenticatedRate: slow, AuthenticatedBurst: 1, AnonymousRate: slow, AnonymousBurst: 1},
			}, "")
			for i, send := range []func(status int){
				func(status int) {
					MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/tags", &api.CreateTagOption{TagName: name(), Target: "main"}).AddTokenAuth(token), status)
				},
				func(status int) {
					MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/releases", &api.CreateReleaseOption{TagName: name(), Target: "main"}).AddTokenAuth(token), status)
				},
				func(status int) {
					tag := name()
					session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/releases/new", map[string]string{"tag_name": tag, "tag_target": "main", "title": tag}), status)
				},
				// an edit can publish a draft, which makes its tag
				func(status int) {
					title := "edited"
					MakeRequest(t, NewRequestWithJSON(t, "PATCH", fmt.Sprintf("%s/releases/%d", repo.APIURL(), edited.ID), &api.EditReleaseOption{Title: title}).AddTokenAuth(token), status)
				},
				func(status int) {
					session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/releases/edit/"+edited.TagName, map[string]string{"title": "edited"}), status)
				},
			} {
				ratelimit.ResetForTest()
				send([]int{http.StatusCreated, http.StatusCreated, http.StatusSeeOther, http.StatusOK, http.StatusSeeOther}[i])
				send(http.StatusTooManyRequests)
			}
		})

		t.Run("a target's name is read as git reads it", func(t *testing.T) {
			searches := 0
			search := release_service.SearchTagTarget
			defer test.MockVariableValue(&release_service.SearchTagTarget, func(ctx context.Context, repoPath, commitID string) (string, error) {
				searches++
				return search(ctx, repoPath, commitID)
			})()
			// tags on main, named like another ref and like a commit ID: as a target, git reads the other ref and the commit
			pullName := fmt.Sprintf("pull/%d/head", fork.Index)
			for _, tag := range []string{pullName, foreign} {
				require.NoError(t, git.NewCommand(t.Context(), "update-ref").AddDynamicArguments(git.TagPrefix+tag, tip).Run(&git.RunOpts{Dir: repo.RepoPath()}))
				created := name()
				MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/releases", &api.CreateReleaseOption{TagName: created, Target: tag}).AddTokenAuth(token), http.StatusUnprocessableEntity)
				MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/tags", &api.CreateTagOption{TagName: created, Target: tag}).AddTokenAuth(token), http.StatusUnprocessableEntity)
				resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/releases/new", map[string]string{"tag_name": created, "tag_target": tag, "title": created}), http.StatusOK)
				assert.Contains(t, resp.Body.String(), "must be a branch, a tag")
				session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/releases/new", map[string]string{"tag_name": created, "tag_target": tag, "tag_only": "1"}), http.StatusSeeOther)
				flashError(t)
				noTag(t, created)
				// the tag itself, by its full name, is a tag
				created = name()
				MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/releases", &api.CreateReleaseOption{TagName: created, Target: git.TagPrefix + tag}).AddTokenAuth(token), http.StatusCreated)
				tagged(t, created, tip)
			}

			// a branch and a tag of one name: the tag, as git reads it, and without a search
			require.NoError(t, git.NewCommand(t.Context(), "update-ref").AddDynamicArguments(git.BranchPrefix+"both", tip).Run(&git.RunOpts{Dir: repo.RepoPath()}))
			require.NoError(t, gitRepo.CreateTag("both", old))
			searches = 0
			created := name()
			MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/releases", &api.CreateReleaseOption{TagName: created, Target: "both"}).AddTokenAuth(token), http.StatusCreated)
			tagged(t, created, old)
			created = name()
			session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/releases/new", map[string]string{"tag_name": created, "tag_target": "both", "title": created}), http.StatusSeeOther)
			tagged(t, created, old)
			assert.Zero(t, searches)
		})

		t.Run("web tag from a commit, branch or tag page", func(t *testing.T) {
			link := repo.Link() + "/branches/_new/"
			tag := name()
			session.MakeRequest(t, NewRequestWithValues(t, "POST", link+"commit/"+foreign, map[string]string{"new_branch_name": tag, "create_tag": "true"}), http.StatusSeeOther)
			flashError(t)
			noTag(t, tag)
			for from, commit := range map[string]string{"branch/main": tip, "tag/base-tag": old, "commit/" + old: old} {
				tag := name()
				session.MakeRequest(t, NewRequestWithValues(t, "POST", link+from, map[string]string{"new_branch_name": tag, "create_tag": "true"}), http.StatusSeeOther)
				tagged(t, tag, commit)
			}
		})
	})
}

// The merge queue's build branches hold pull request content: no tag, release or manual run is made from them, and
// only the queue's own event runs on them.
func TestActionsHardeningMergeQueueBranches(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		repo := forgery.CreateRepository(t, nil, &forgery.CreateRepositoryOptions{Files: forgery.FilesInit{}})
		forgery.EnableRepoUnits(t, repo, unit_model.TypeCode, unit_model.TypePullRequests, unit_model.TypeReleases)
		forgery.EnableRepoUnit(t, repo, unit_model.TypeActions, nil)
		owner := repo.Owner
		session := loginUser(t, owner.Name)
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
		workflow := func(name, on string) *files_service.ChangeRepoFile {
			return &files_service.ChangeRepoFile{Operation: "create", TreePath: ".forgejo/workflows/" + name, ContentReader: strings.NewReader(on + `
jobs:
  test:
    runs-on: docker
    steps:
      - run: true
`)}
		}
		_, err := files_service.ChangeRepoFiles(t.Context(), repo, owner, &files_service.ChangeRepoFilesOptions{
			Files: []*files_service.ChangeRepoFile{
				workflow("queue.yml", "on:\n  merge_group:\n    types: [checks_requested]"),
				workflow("any.yml", "on: [push, create, delete, workflow_dispatch]"),
			},
		})
		require.NoError(t, err)
		session.MakeRequest(t, NewRequestWithValues(t, "POST", fmt.Sprintf("/%s/settings/branches/edit", repo.FullName()), map[string]string{
			"rule_name": "main", "enable_push": "all", "enable_status_check": "true", "status_check_contexts": "ci", "require_merge_queue": "true",
		}), http.StatusSeeOther)

		_, err = files_service.ChangeRepoFiles(t.Context(), repo, owner, &files_service.ChangeRepoFilesOptions{
			OldBranch: "main", NewBranch: "topic",
			Files: []*files_service.ChangeRepoFile{{Operation: "create", TreePath: "topic.txt", ContentReader: strings.NewReader("topic")}},
		})
		require.NoError(t, err)
		testPullCreate(t, session, owner.Name, repo.Name, true, "main", "topic", "topic")
		pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: repo.ID, HeadBranch: "topic"})
		gitRepo, err := gitrepo.OpenRepository(t.Context(), repo)
		require.NoError(t, err)
		defer gitRepo.Close()
		head, err := gitRepo.GetRefCommitID(pr.GetGitRefName())
		require.NoError(t, err)
		setStatus(t, APITestContext{Session: session, Token: token, Username: owner.Name, Reponame: repo.Name}, head, api.CommitStatusSuccess)
		testPullMergeForm(t, session, http.StatusOK, owner.Name, repo.Name, strconv.FormatInt(pr.Index, 10), optionsPullMerge{"do": "merge"})
		settleMergeQueues(t)

		entry, err := pull_model.GetMergeQueueEntryByPullID(t.Context(), pr.ID)
		require.NoError(t, err)
		build := entry.TempBranch()
		buildCommit, err := gitRepo.GetBranchCommitID(build)
		require.NoError(t, err)
		runs := func(t *testing.T, event string) []*actions_model.ActionRun {
			t.Helper()
			var found []*actions_model.ActionRun
			require.NoError(t, db.GetEngine(t.Context()).Where("repo_id = ? AND trigger_event = ?", repo.ID, event).Find(&found))
			return found
		}

		t.Run("only the queue's event runs on a build branch", func(t *testing.T) {
			var onBuild []*actions_model.ActionRun
			require.NoError(t, db.GetEngine(t.Context()).Where("repo_id = ?", repo.ID).Find(&onBuild))
			queued := 0
			for _, run := range onBuild {
				if run.Ref == git.BranchPrefix+build || run.CommitSHA == buildCommit {
					assert.Equal(t, "merge_group", run.TriggerEvent)
					queued++
				}
			}
			assert.Equal(t, 1, queued)
		})

		t.Run("no tag or release from a build branch or its commit", func(t *testing.T) {
			for i, target := range []string{buildCommit, build, git.BranchPrefix + build} {
				tag := fmt.Sprintf("from-build-%d", i)
				MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/releases", &api.CreateReleaseOption{TagName: tag, Target: target}).AddTokenAuth(token), http.StatusUnprocessableEntity)
				MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/tags", &api.CreateTagOption{TagName: tag, Target: target}).AddTokenAuth(token), http.StatusUnprocessableEntity)
				resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/releases/new", map[string]string{"tag_name": tag, "tag_target": target, "title": tag}), http.StatusOK)
				assert.Contains(t, resp.Body.String(), "must be a branch, a tag")
				assert.False(t, gitRepo.IsTagExist(tag))
			}
			// nor by a tag that is named like the build branch: the name is read as the branch
			require.NoError(t, git.NewCommand(t.Context(), "update-ref").AddDynamicArguments(git.TagPrefix+"heads/"+build, head).Run(&git.RunOpts{Dir: repo.RepoPath()}))
			MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/releases", &api.CreateReleaseOption{TagName: "from-build-tag", Target: "heads/" + build}).AddTokenAuth(token), http.StatusUnprocessableEntity)
			MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/tags", &api.CreateTagOption{TagName: "from-build-tag", Target: "heads/" + build}).AddTokenAuth(token), http.StatusUnprocessableEntity)
			resp := session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/releases/new", map[string]string{"tag_name": "from-build-tag", "tag_target": "heads/" + build, "title": "x"}), http.StatusOK)
			assert.Contains(t, resp.Body.String(), "must be a branch, a tag")
			assert.False(t, gitRepo.IsTagExist("from-build-tag"))
			MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/releases", &api.CreateReleaseOption{TagName: "from-topic", Target: "topic"}).AddTokenAuth(token), http.StatusCreated)
		})

		t.Run("no manual run on a build branch", func(t *testing.T) {
			dispatches := len(runs(t, "workflow_dispatch"))
			webDispatch := func(ref string) string {
				session.SetCookie(&http.Cookie{Name: app_context.CookieNameFlash, Value: "", MaxAge: -1})
				session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/actions/manual", map[string]string{"ref": ref, "workflow": "any.yml"}), http.StatusSeeOther)
				return bwFlash(session)
			}
			for _, ref := range []string{build, git.BranchPrefix + build, "heads/" + build} {
				MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/actions/workflows/any.yml/dispatches",
					&api.DispatchWorkflowOption{Ref: ref}).AddTokenAuth(token), http.StatusUnprocessableEntity)
				assert.Contains(t, webDispatch(ref), "error")
			}
			assert.Len(t, runs(t, "workflow_dispatch"), dispatches)

			MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/actions/workflows/any.yml/dispatches",
				&api.DispatchWorkflowOption{Ref: "topic"}).AddTokenAuth(token), http.StatusNoContent)
			assert.NotContains(t, webDispatch("topic"), "error")
			assert.Len(t, runs(t, "workflow_dispatch"), dispatches+2)
		})
	})
}

// A schedule belongs to whoever pushed the default branch last: its runs get Key Vault secrets only while that is a
// person who can write the code.
func TestActionsHardeningSchedulePusher(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		fake := externalsecrettest.New(t)
		fake.Set("db-password", "", "hunter2-from-vault")
		ctx := t.Context()
		const cronPath = ".forgejo/workflows/cron.yml"
		cron := func(hour int) string {
			return fmt.Sprintf(`on:
  schedule:
    - cron: '0 %d 1 1 *'
jobs:
  job1:
    runs-on: cron-runner
    steps:
      - run: echo ${{ secrets.DB }}
`, hour)
		}

		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		writer := forgery.CreateUser(t, nil)
		repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{Name: "hardening-schedule", Files: forgery.FilesInit{}})
		forgery.EnableRepoUnit(t, repo, unit_model.TypeActions, nil)
		require.NoError(t, repo_module.AddCollaborator(ctx, repo, writer, perm.AccessModeWrite))
		// push adds files to the default branch as pusher: every such push makes the repository's schedules again
		pushes := 0
		push := func(t *testing.T, pusher *user_model.User, files ...*files_service.ChangeRepoFile) {
			t.Helper()
			pushes++
			files = append(files, &files_service.ChangeRepoFile{Operation: "create", TreePath: fmt.Sprintf("push-%d.txt", pushes), ContentReader: strings.NewReader("pushed")})
			_, err := files_service.ChangeRepoFiles(git.DefaultContext, repo, pusher, &files_service.ChangeRepoFilesOptions{
				Files: files, OldBranch: "main", NewBranch: "main", Message: "push",
			})
			require.NoError(t, err)
		}
		push(t, writer, &files_service.ChangeRepoFile{Operation: "create", TreePath: cronPath, ContentReader: strings.NewReader(cron(1))}, &files_service.ChangeRepoFile{Operation: "create", TreePath: ".forgejo/workflows/bump.yml", ContentReader: strings.NewReader(`on:
  workflow_dispatch:
jobs:
  bump:
    runs-on: bump-runner
    steps:
      - run: echo bump
`)})

		ref := tickReference(t, tickVaultGrant(t, "hardening-schedule", user2.ID, repo), 0, repo.ID, "DB", "db-password", "")
		require.NoError(t, db.Insert(ctx, &secret_model.ReferenceTick{RepoID: repo.ID, WorkflowPath: cronPath, JobID: "job1", SecretID: ref.ID, TickedBy: user2.ID}))
		token2 := getTokenForLoggedInUser(t, loginUser(t, user2.Name), auth_model.AccessTokenScopeWriteRepository)
		var registration struct {
			Token string `json:"token"`
		}
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", repo.APIURL()+"/actions/runners/registration-token").AddTokenAuth(token2), http.StatusOK), &registration)
		removeRegistrationTokenOnCleanup(t, registration.Token)
		cronRunner, bumpRunner := newMockRunner(), newMockRunner()
		cronRunner.doRegister(t, "hardening-cron", registration.Token, []string{"cron-runner"})
		bumpRunner.doRegister(t, "hardening-bump", registration.Token, []string{"bump-runner"})

		// scheduled starts a run of the schedule as the cron task does, and returns who owns the schedule and what
		// the job got
		scheduled := func(t *testing.T) (int64, string) {
			t.Helper()
			schedule := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionSchedule{RepoID: repo.ID})
			require.NoError(t, actions_service.CreateScheduleTask(ctx, schedule))
			task := cronRunner.fetchTask(t)
			value, has := task.Secrets["DB"]
			require.True(t, has)
			if value == "" {
				assert.Contains(t, taskLog(t, task.Id), actions_service.NotReleasedNotice(1, 0, 0))
			}
			cronRunner.succeedAtTask(t, task)
			return schedule.TriggerUserID, value
		}

		t.Run("a person's push", func(t *testing.T) {
			owner, value := scheduled(t)
			assert.Equal(t, writer.ID, owner)
			assert.Equal(t, "hunter2-from-vault", value)
		})

		t.Run("a push with a job token", func(t *testing.T) {
			MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/actions/workflows/bump.yml/dispatches",
				&api.DispatchWorkflowOption{Ref: "main"}).AddTokenAuth(token2), http.StatusNoContent)
			task := bumpRunner.fetchTask(t)
			jobToken := task.Secrets["FORGEJO_TOKEN"]
			require.NotEmpty(t, jobToken)
			// the API's file endpoints refuse a job token: it pushes with git
			clone := *u
			clone.Path = repo.FullName() + ".git"
			clone.User = url.UserPassword("token", jobToken)
			dir := t.TempDir()
			doGitClone(dir, &clone)(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, cronPath), []byte(cron(2)), 0o644))
			require.NoError(t, git.AddChanges(dir, true))
			signature := git.Signature{Email: "bump@example.com", Name: "bump"}
			require.NoError(t, git.CommitChanges(dir, git.CommitChangesOptions{Committer: &signature, Author: &signature, Message: "bump"}))
			doGitPushTestRepository(dir, "origin", "main")(t)
			bumpRunner.succeedAtTask(t, task)

			owner, value := scheduled(t)
			assert.EqualValues(t, user_model.ActionsUserID, owner)
			assert.Empty(t, value)
		})

		t.Run("a person's push again", func(t *testing.T) {
			push(t, writer)
			owner, value := scheduled(t)
			assert.Equal(t, writer.ID, owner)
			assert.Equal(t, "hunter2-from-vault", value)
		})

		t.Run("schedules made again without a push", func(t *testing.T) {
			require.NoError(t, actions_service.DetectAndHandleSchedules(ctx, repo))
			owner, value := scheduled(t)
			assert.EqualValues(t, user_model.ActionsUserID, owner)
			assert.Empty(t, value)

			// a person who changes the default branch owns the schedules made from it
			MakeRequest(t, NewRequestWithJSON(t, "POST", repo.APIURL()+"/branches",
				&api.CreateBranchRepoOption{BranchName: "next", OldRefName: "main"}).AddTokenAuth(token2), http.StatusCreated)
			for _, branch := range []string{"next", "main"} {
				MakeRequest(t, NewRequestWithJSON(t, "PATCH", repo.APIURL(),
					&api.EditRepoOption{DefaultBranch: &branch}).AddTokenAuth(token2), http.StatusOK)
				owner, value = scheduled(t)
				assert.Equal(t, user2.ID, owner)
				assert.Equal(t, "hunter2-from-vault", value)
			}
			require.NoError(t, actions_service.DetectAndHandleSchedules(ctx, repo))

			push(t, writer)
			owner, value = scheduled(t)
			assert.Equal(t, writer.ID, owner)
			assert.Equal(t, "hunter2-from-vault", value)
		})

		t.Run("the person can no longer write the code", func(t *testing.T) {
			require.NoError(t, repo_module.DeleteCollaboration(ctx, repo, writer.ID))
			owner, value := scheduled(t)
			assert.Equal(t, writer.ID, owner)
			assert.Empty(t, value)
		})
	})
}

// A failed conversion of a mirror answers with a fixed text.
func TestActionsHardeningConvertErrorText(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	mirror := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 5})
	require.True(t, mirror.IsMirror)
	token := getTokenForLoggedInUser(t, loginUser(t, user2.Name), auth_model.AccessTokenScopeWriteRepository)

	// without its directory, git fails with a message that names the path
	gone := mirror.RepoPath() + ".gone"
	require.NoError(t, os.Rename(mirror.RepoPath(), gone))
	defer func() { require.NoError(t, os.Rename(gone, mirror.RepoPath())) }()

	resp := MakeRequest(t, NewRequest(t, "POST", mirror.APIURL()+"/convert").AddTokenAuth(token), http.StatusUnprocessableEntity)
	var answer api.APIError
	DecodeJSON(t, resp, &answer)
	assert.Equal(t, "The repository could not be converted. Try again, or ask an administrator to look at the server log.", answer.Message)
	assert.NotContains(t, resp.Body.String(), setting.RepoRootPath)
	assert.NotContains(t, resp.Body.String(), mirror.Name+".git")
	assert.True(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: mirror.ID}).IsMirror)
}
