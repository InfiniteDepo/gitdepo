// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	pull_model "forgejo.org/models/pull"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	api "forgejo.org/modules/structs"
	"forgejo.org/services/forms"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Merging writes the target branch: a fine-grained token needs code:write on top of pull_request:manage on every
// route that merges a pull request, now or later. Category tokens are unchanged.
func TestAPIMergeNeedsCodeWrite(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		owner := forgery.CreateUser(t, nil)
		session := loginUser(t, owner.Name)
		prOnly := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopePullRequestManage)
		both := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopePullRequestManage, auth_model.AccessTokenScopeCodeWrite)
		full := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)

		newRepo := func(t *testing.T, queue bool) (*repo_model.Repository, APITestContext) {
			t.Helper()
			repo := forgery.CreateRepository(t, owner, &forgery.CreateRepositoryOptions{Files: forgery.MapFS{"README.md": forgery.MapFile("fine")}})
			if queue {
				session.MakeRequest(t, NewRequestWithValues(t, "POST", repo.Link()+"/settings/branches/edit", map[string]string{
					"rule_name": "main", "enable_push": "all", "enable_status_check": "true", "status_check_contexts": "ci", "require_merge_queue": "true",
				}), http.StatusSeeOther)
			}
			return repo, APITestContext{Session: session, Token: full, Username: owner.Name, Reponame: repo.Name}
		}
		pull := func(pr *issues_model.PullRequest) *issues_model.PullRequest {
			return unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
		}
		queued := func(prs ...*issues_model.PullRequest) (n int) {
			for _, pr := range prs {
				n += unittest.GetCount(t, &pull_model.MergeQueueEntry{PullID: pr.ID})
			}
			return n
		}
		// the pull request check after a push or merge must be done before a merge is accepted
		settled := func(t *testing.T, pr *issues_model.PullRequest) {
			t.Helper()
			require.Eventually(t, func() bool {
				p := &issues_model.PullRequest{}
				has, err := db.GetEngine(db.DefaultContext).ID(pr.ID).Get(p)
				return err == nil && has && p.Status != issues_model.PullRequestStatusChecking && !pullTaskRunning()
			}, 15*time.Second, 50*time.Millisecond)
		}

		t.Run("merge and auto merge", func(t *testing.T) {
			repo, statusCtx := newRepo(t, false)
			stackCommit(t, owner, repo, "main", "one", "create", "one.txt", "one")
			stackCommit(t, owner, repo, "main", "two", "create", "two.txt", "two")
			one, two := stackPull(t, owner, repo, "main", "one"), stackPull(t, owner, repo, "main", "two")
			merge := func(mount string, pr *issues_model.PullRequest, token string, auto bool, status int) {
				t.Helper()
				settled(t, pr)
				req := NewRequestWithJSON(t, "POST", fmt.Sprintf("%s/pulls/%d/merge", mount, pr.Index), &forms.MergePullRequestForm{Do: "merge", MergeWhenChecksSucceed: auto})
				MakeRequest(t, req.AddTokenAuth(token), status)
			}
			byName, byID := "/api/v1/repos/"+repo.FullName(), fmt.Sprintf("/api/v1/repositories/%d", repo.ID)
			autoMerges := func() int { return unittest.GetCount(t, &pull_model.AutoMerge{PullID: one.ID}) }

			// a pending check, so an auto merge is scheduled rather than done at once
			setStatus(t, statusCtx, stackHeads(t, repo, one)[0].HeadCommitID, api.CommitStatusPending)
			for _, mount := range []string{byName, byID} {
				merge(mount, one, prOnly, false, http.StatusForbidden)
				merge(mount, one, prOnly, true, http.StatusForbidden)
			}
			assert.False(t, pull(one).HasMerged)
			assert.Zero(t, autoMerges())

			merge(byName, one, both, true, http.StatusCreated)
			assert.Equal(t, 1, autoMerges())
			// cancelling writes no code
			MakeRequest(t, NewRequestf(t, "DELETE", "%s/pulls/%d/merge", byName, one.Index).AddTokenAuth(prOnly), http.StatusNoContent)
			assert.Zero(t, autoMerges())

			merge(byName, one, both, false, http.StatusOK)
			assert.True(t, pull(one).HasMerged)
			merge(byID, two, full, false, http.StatusOK)
			assert.True(t, pull(two).HasMerged)
		})

		t.Run("merge queue", func(t *testing.T) {
			for _, c := range []struct {
				name, token string
			}{{"fine", both}, {"category", full}} {
				t.Run(c.name, func(t *testing.T) {
					repo, statusCtx := newRepo(t, true)
					prs := addPullStack(t, owner, repo) // main <- a <- b <- c
					stack := &api.AddStackToMergeQueueOption{Do: "merge"}
					for _, h := range stackHeads(t, repo, prs...) {
						setStatus(t, statusCtx, h.HeadCommitID, api.CommitStatusSuccess)
						stack.PullRequests = append(stack.PullRequests, api.StackHeadOption{Number: h.Index, HeadSHA: h.HeadCommitID})
					}
					byName, byID := "/api/v1/repos/"+repo.FullName(), fmt.Sprintf("/api/v1/repositories/%d", repo.ID)
					add := func(mount, token string, status int) {
						t.Helper()
						settled(t, prs[0])
						req := NewRequestWithJSON(t, "POST", fmt.Sprintf("%s/pulls/%d/merge-queue", mount, prs[0].Index), &forms.MergePullRequestForm{Do: "merge"})
						MakeRequest(t, req.AddTokenAuth(token), status)
						settleMergeQueues(t)
					}
					addStack := func(mount, token string, status int) {
						t.Helper()
						settled(t, prs[2])
						req := NewRequestWithJSON(t, "POST", fmt.Sprintf("%s/pulls/%d/stack/merge-queue", mount, prs[2].Index), stack)
						MakeRequest(t, req.AddTokenAuth(token), status)
						settleMergeQueues(t)
					}

					for _, mount := range []string{byName, byID} {
						add(mount, prOnly, http.StatusForbidden)
						addStack(mount, prOnly, http.StatusForbidden)
					}
					assert.Zero(t, queued(prs...))

					add(byName, c.token, http.StatusCreated)
					assert.Equal(t, 1, queued(prs...))
					// leaving the queue writes no code
					MakeRequest(t, NewRequestf(t, "DELETE", "%s/pulls/%d/merge-queue", byName, prs[0].Index).AddTokenAuth(prOnly), http.StatusNoContent)
					settleMergeQueues(t)
					assert.Zero(t, queued(prs...))

					addStack(byID, c.token, http.StatusCreated)
					assert.Equal(t, 3, queued(prs...))
					for _, pr := range prs {
						assert.False(t, pull(pr).HasMerged)
					}
				})
			}
		})

		// The web merge routes take no token at all: only a session signs in there, so a token of any scope is not read
		// and a private repository stays hidden.
		t.Run("web", func(t *testing.T) {
			repo, _ := newRepo(t, false)
			prs := addPullStack(t, owner, repo)
			settled(t, prs[0])
			_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE repository SET is_private = ? WHERE id = ?", true, repo.ID)
			require.NoError(t, err)
			for _, token := range []string{prOnly, both, full} {
				for _, path := range []string{"merge", "merge_stack"} {
					req := NewRequestWithValues(t, "POST", fmt.Sprintf("%s/pulls/%d/%s", repo.Link(), prs[0].Index, path), map[string]string{"do": "merge"})
					MakeRequest(t, req.AddTokenAuth(token), http.StatusNotFound)
				}
			}
			assert.False(t, pull(prs[0]).HasMerged)
			// the session still merges there
			testPullMergeForm(t, session, http.StatusOK, owner.Name, repo.Name, "1", optionsPullMerge{"do": "merge"})
			assert.True(t, pull(prs[0]).HasMerged)
		})

		// The Bitbucket REST subset names no fine-grained scope, so its merge needs the category scope.
		t.Run("rest", func(t *testing.T) {
			const merge = "/rest/api/1.0/projects/user2/repos/repo1/pull-requests/2/merge"
			MakeRequest(t, NewRequestWithJSON(t, "POST", merge, map[string]any{}).AddTokenAuth(both), http.StatusForbidden)
		})
	})
}

// Protection rules are repository settings: creating, editing or deleting one needs the repository category scope
// (and repository admin). A token of every fine-grained scope is refused, under every mount.
func TestAPIProtectionNeedsRepositoryScope(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		fine := getUserToken(t, "user2", allFineScopes(t)...)
		full := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)

		for i, mount := range fineScopeMounts(t) {
			t.Run(mount.api, func(t *testing.T) {
				name := fmt.Sprintf("fine-%d", i)
				send := func(method, path string, body any, token string, status int) {
					t.Helper()
					MakeRequest(t, NewRequestWithJSON(t, method, mount.api+path, body).AddTokenAuth(token), status)
				}

				t.Run("branch", func(t *testing.T) {
					rules := func() int { return unittest.GetCount(t, &git_model.ProtectedBranch{RepoID: mount.repoID}) }
					rule := func() git_model.ProtectedBranch {
						return *unittest.AssertExistsAndLoadBean(t, &git_model.ProtectedBranch{RepoID: mount.repoID, RuleName: name})
					}
					create := &api.CreateBranchProtectionOption{RuleName: name, RequiredApprovals: 1}
					edit := &api.EditBranchProtectionOption{EnablePush: new(bool)}

					before := rules()
					send("POST", "/branch_protections", create, fine, http.StatusForbidden)
					assert.Equal(t, before, rules())
					send("POST", "/branch_protections", create, full, http.StatusCreated)

					stored := rule()
					send("PATCH", "/branch_protections/"+name, &api.EditBranchProtectionOption{RequiredApprovals: new(int64)}, fine, http.StatusForbidden)
					send("DELETE", "/branch_protections/"+name, nil, fine, http.StatusForbidden)
					assert.Equal(t, stored, rule())
					// reading the rules stays with code:manage
					send("GET", "/branch_protections", nil, fine, http.StatusOK)
					send("GET", "/branch_protections/"+name, nil, fine, http.StatusOK)
					send("GET", "/branch_protections", nil, getUserToken(t, "user2", auth_model.AccessTokenScopeCodeWrite), http.StatusForbidden)

					send("PATCH", "/branch_protections/"+name, edit, full, http.StatusOK)
					send("DELETE", "/branch_protections/"+name, nil, full, http.StatusNoContent)
					assert.Equal(t, before, rules())
				})

				t.Run("tag", func(t *testing.T) {
					rules := func() int { return unittest.GetCount(t, &git_model.ProtectedTag{RepoID: mount.repoID}) }
					create := &api.CreateTagProtectionOption{NamePattern: name + "-*", WhitelistUsernames: []string{"user2"}}
					renamed := name + "-v*"

					before := rules()
					send("POST", "/tag_protections", create, fine, http.StatusForbidden)
					assert.Equal(t, before, rules())
					var tag api.TagProtection
					DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", mount.api+"/tag_protections", create).AddTokenAuth(full), http.StatusCreated), &tag)
					link := fmt.Sprintf("/tag_protections/%d", tag.ID)

					send("PATCH", link, &api.EditTagProtectionOption{NamePattern: &renamed}, fine, http.StatusForbidden)
					send("DELETE", link, nil, fine, http.StatusForbidden)
					assert.Equal(t, name+"-*", unittest.AssertExistsAndLoadBean(t, &git_model.ProtectedTag{ID: tag.ID}).NamePattern)
					send("GET", "/tag_protections", nil, fine, http.StatusOK)
					send("GET", link, nil, fine, http.StatusOK)

					send("PATCH", link, &api.EditTagProtectionOption{NamePattern: &renamed}, full, http.StatusOK)
					assert.Equal(t, renamed, unittest.AssertExistsAndLoadBean(t, &git_model.ProtectedTag{ID: tag.ID}).NamePattern)
					send("DELETE", link, nil, full, http.StatusNoContent)
					assert.Equal(t, before, rules())
				})
			})
		}

		// organization and project rules and the Bitbucket REST subset name no fine-grained scope
		t.Run("other levels", func(t *testing.T) {
			group := unittest.AssertExistsAndLoadBean(t, &repo_model.RepoGroup{OwnerID: 3, Name: "fine"})
			before := unittest.GetCount(t, &git_model.ProtectedBranch{OrgID: 3})
			for _, path := range []string{
				"/api/v1/orgs/org3/branch_protections",
				fmt.Sprintf("/api/v1/orgs/org3/projects/%d/branch_protections", group.ID),
				"/rest/branch-permissions/2.0/projects/user2/repos/repo1/restrictions",
			} {
				MakeRequest(t, NewRequestWithJSON(t, "POST", path, map[string]any{"rule_name": "fine"}).AddTokenAuth(fine), http.StatusForbidden)
			}
			assert.Equal(t, before, unittest.GetCount(t, &git_model.ProtectedBranch{OrgID: 3}))
		})
	})
}
