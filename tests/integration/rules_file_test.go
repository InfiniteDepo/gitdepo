// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"encoding/base64"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	org_model "forgejo.org/models/organization"
	"forgejo.org/models/perm"
	unit_model "forgejo.org/models/unit"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	api "forgejo.org/modules/structs"
	"forgejo.org/services/forms"
	"forgejo.org/tests"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rfEnv is a new repository of user2 with user4 and user5 as writers. user2 authors the pull requests.
type rfEnv struct {
	t      *testing.T
	owner  APITestContext
	writer map[string]APITestContext
	repo   *api.Repository
}

func newRFEnv(t *testing.T, name string) *rfEnv {
	e := &rfEnv{t: t, writer: map[string]APITestContext{}}
	e.owner = NewAPITestContext(t, "user2", name, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteUser)
	req := NewRequestWithJSON(t, "POST", "/api/v1/user/repos", &api.CreateRepoOption{Name: name, AutoInit: true, Readme: "Default"}).AddTokenAuth(e.owner.Token)
	DecodeJSON(t, e.owner.Session.MakeRequest(t, req, http.StatusCreated), &e.repo)
	for _, user := range []string{"user4", "user5"} {
		e.do("PUT", "/collaborators/"+user, &api.AddCollaboratorOption{Permission: new("write")}, http.StatusNoContent)
		e.writer[user] = NewAPITestContext(t, user, name, auth_model.AccessTokenScopeWriteRepository)
	}
	return e
}

func (e *rfEnv) do(method, path string, body any, expected int) []byte {
	e.t.Helper()
	req := NewRequestWithJSON(e.t, method, "/api/v1/repos/user2/"+e.repo.Name+path, body).AddTokenAuth(e.owner.Token)
	return e.owner.Session.MakeRequest(e.t, req, expected).Body.Bytes()
}

func (e *rfEnv) branch(name string) {
	e.t.Helper()
	e.do("POST", "/branches", &api.CreateBranchRepoOption{BranchName: name, OldRefName: e.repo.DefaultBranch}, http.StatusCreated)
}

// setFile creates or replaces a file on branch, on a new branch newBranch if set.
func (e *rfEnv) setFile(branch, newBranch, path, content string) {
	e.t.Helper()
	op := &api.ChangeFileOperation{Operation: "create", Path: path, ContentBase64: base64.StdEncoding.EncodeToString([]byte(content))}
	req := NewRequestf(e.t, "GET", "/api/v1/repos/user2/%s/contents/%s?ref=%s", e.repo.Name, path, url.QueryEscape(branch)).AddTokenAuth(e.owner.Token)
	if resp := e.owner.Session.MakeRequest(e.t, req, NoExpectedStatus); resp.Code == http.StatusOK {
		var existing api.ContentsResponse
		DecodeJSON(e.t, resp, &existing)
		op.Operation, op.SHA = "update", existing.SHA
	}
	e.do("POST", "/contents", &api.ChangeFilesOptions{
		FileOptions: api.FileOptions{BranchName: branch, NewBranchName: newBranch, Message: "change " + path},
		Files:       []*api.ChangeFileOperation{op},
	}, http.StatusCreated)
}

// pr opens a pull request into base from a new head branch that sets path to content.
func (e *rfEnv) pr(base, head, path, content string) int64 {
	e.t.Helper()
	e.setFile(base, head, path, content)
	pr, err := doAPICreatePullRequest(e.owner, "user2", e.repo.Name, base, head)(e.t)
	require.NoError(e.t, err)
	return pr.Index
}

func (e *rfEnv) approve(user string, index int64) {
	e.t.Helper()
	ctx := e.writer[user]
	req := NewRequestWithJSON(e.t, "POST", fmt.Sprintf("/api/v1/repos/user2/%s/pulls/%d/reviews", e.repo.Name, index), &api.CreatePullReviewOptions{Event: api.ReviewStateApproved}).AddTokenAuth(ctx.Token)
	ctx.Session.MakeRequest(e.t, req, http.StatusOK)
}

func (e *rfEnv) settle(index int64) {
	e.t.Helper()
	require.Eventually(e.t, func() bool {
		pr := &issues_model.PullRequest{}
		has, err := db.GetEngine(db.DefaultContext).Where("base_repo_id = ? AND `index` = ?", e.repo.ID, index).Get(pr)
		return err == nil && has && pr.Status != issues_model.PullRequestStatusChecking && !pullTaskRunning()
	}, 15*time.Second, 50*time.Millisecond)
}

// vetoes returns the checks that block user2's merge, by check.
func (e *rfEnv) vetoes(index int64) map[string]string {
	e.t.Helper()
	e.settle(index)
	var check api.PullMergeCheck
	require.NoError(e.t, json.Unmarshal(e.do("GET", fmt.Sprintf("/pulls/%d/merge-check", index), nil, http.StatusOK), &check))
	vetoes := map[string]string{}
	for _, v := range check.Vetoes {
		vetoes[v.Check] = v.Message
	}
	return vetoes
}

func (e *rfEnv) merge(index int64, force bool, expected int) {
	e.t.Helper()
	e.settle(index)
	e.do("POST", fmt.Sprintf("/pulls/%d/merge", index), &forms.MergePullRequestForm{Do: "merge", ForceMerge: force}, expected)
}

func rulesYAML(checks string) string {
	return "version: 1\nbranches:\n  - match: \"*\"\n    checks: {" + checks + "}\n"
}

func TestRulesFile(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		// the file adds a requirement where the UI sets none
		t.Run("Adds", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e := newRFEnv(t, "rf-adds")
			e.branch("target")
			e.setFile("target", "", ".gitdepo/rules.yaml", rulesYAML("minApprovals: 1"))
			index := e.pr("target", "feature", "a.txt", "a")

			assert.Contains(t, e.vetoes(index), "approvals")
			e.merge(index, false, http.StatusMethodNotAllowed)
			// a rules file has no admin exemption: the owner can't force the merge
			e.merge(index, true, http.StatusMethodNotAllowed)
			e.approve("user4", index)
			assert.Empty(t, e.vetoes(index))
			e.merge(index, false, http.StatusOK)
		})

		// a file that asks for less than the branch rule leaves the branch rule as it is
		t.Run("CannotWeaken", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e := newRFEnv(t, "rf-weaken")
			e.branch("target")
			e.setFile("target", "", ".gitdepo/rules.yaml", rulesYAML("minApprovals: 0, buildsGreen: false, resetApprovals: codeOwners"))
			e.do("POST", "/branch_protections", &api.CreateBranchProtectionOption{
				RuleName: "target", ApplyToAdmins: true, RequiredApprovals: 2, EnableStatusCheck: true, StatusCheckContexts: []string{"ci"},
			}, http.StatusCreated)
			index := e.pr("target", "feature", "a.txt", "a")

			e.approve("user4", index)
			vetoes := e.vetoes(index)
			assert.Contains(t, vetoes, "approvals")
			assert.Contains(t, vetoes, "status_checks")
			e.merge(index, false, http.StatusMethodNotAllowed)
		})

		// the target branch's file decides, not the one the pull request brings
		t.Run("TargetNotSource", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e := newRFEnv(t, "rf-target")
			e.branch("target")
			e.setFile("target", "", ".gitdepo/rules.yaml", rulesYAML("minApprovals: 1"))
			index := e.pr("target", "feature", ".gitdepo/rules.yaml", rulesYAML("minApprovals: 0"))
			assert.Contains(t, e.vetoes(index), "approvals")
			e.merge(index, false, http.StatusMethodNotAllowed)

			// and a file that only the pull request brings asks for nothing yet
			e.branch("plain")
			index = e.pr("plain", "feature2", ".gitdepo/rules.yaml", rulesYAML("minApprovals: 2"))
			assert.Empty(t, e.vetoes(index))
		})

		// a target branch without a file follows the default branch's file
		t.Run("DefaultBranchFallback", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e := newRFEnv(t, "rf-fallback")
			e.branch("release")
			e.setFile(e.repo.DefaultBranch, "", ".gitdepo/rules.yaml", "version: 1\nbranches:\n  - match: release\n    checks: {minApprovals: 1}\n")
			index := e.pr("release", "feature", "a.txt", "a")
			assert.Contains(t, e.vetoes(index), "approvals")

			// its own file replaces the default branch's
			e.setFile("release", "", ".gitdepo/rules.yaml", "version: 1\nbranches: []\n")
			assert.Empty(t, e.vetoes(index))
		})

		// an invalid file blocks merges into the branch and says why, on the page and in the API
		t.Run("Invalid", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e := newRFEnv(t, "rf-invalid")
			e.branch("target")
			e.setFile("target", "", ".gitdepo/rules.yaml", rulesYAML("minApprovals: <b>x</b>"))
			index := e.pr("target", "feature", "a.txt", "a")

			vetoes := e.vetoes(index)
			require.Contains(t, vetoes, "rules_file")
			assert.Contains(t, vetoes["rules_file"], ".gitdepo/rules.yaml of the branch target is invalid: ")
			assert.Contains(t, vetoes["rules_file"], "<b>x</b>", "a code reader sees the problems")
			assert.NotContains(t, vetoes, "rules_file_change", "the pull request doesn't change the file")
			e.merge(index, true, http.StatusMethodNotAllowed)

			resp := e.owner.Session.MakeRequest(t, NewRequestf(t, "GET", "/user2/%s/pulls/%d", e.repo.Name, index), http.StatusOK)
			// the owner, an admin, is offered no force merge the server refuses
			assert.Equal(t, "false", canMergeNow(t, resp.Body.String()))
			doc := NewHTMLParser(t, resp.Body)
			assert.Contains(t, doc.Find(".merge.box .rules-file-errors").Text(), "is invalid")
			assert.Contains(t, doc.Find("ul.rules-file-errors li").Text(), "<b>x</b>", "shown as text")
			assert.Equal(t, 0, doc.Find("ul.rules-file-errors b").Length())

			// fixing the file on the target branch unblocks it
			e.setFile("target", "", ".gitdepo/rules.yaml", rulesYAML("minApprovals: 0"))
			assert.Empty(t, e.vetoes(index))
		})

		// a pull request can't merge an invalid file into the branch, which would block every merge after it
		t.Run("InvalidChange", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e := newRFEnv(t, "rf-invalid-change")
			e.branch("target")
			index := e.pr("target", "feature", ".gitdepo/rules.yaml", rulesYAML("minApprovals: <b>x</b>"))

			vetoes := e.vetoes(index)
			require.Contains(t, vetoes, "rules_file_change")
			assert.Contains(t, vetoes["rules_file_change"], "changes the rules file .gitdepo/rules.yaml to an invalid one: ")
			assert.Contains(t, vetoes["rules_file_change"], "<b>x</b>")
			assert.NotContains(t, vetoes, "rules_file", "the target branch has no file")
			e.merge(index, true, http.StatusMethodNotAllowed)

			resp := e.owner.Session.MakeRequest(t, NewRequestf(t, "GET", "/user2/%s/pulls/%d", e.repo.Name, index), http.StatusOK)
			assert.Equal(t, "false", canMergeNow(t, resp.Body.String()))
			doc := NewHTMLParser(t, resp.Body)
			assert.Contains(t, doc.Find(".merge.box .rules-file-change-errors").Text(), "to an invalid one")
			assert.Contains(t, doc.Find("ul.rules-file-errors li").Text(), "<b>x</b>")

			// a valid file merges, and the next pull request is checked against it
			e.setFile("feature", "", ".gitdepo/rules.yaml", rulesYAML("minApprovals: 1"))
			assert.NotContains(t, e.vetoes(index), "rules_file_change")
			e.merge(index, false, http.StatusOK)
			next := e.pr("target", "next", "b.txt", "b")
			assert.Contains(t, e.vetoes(next), "approvals")
		})

		// the problems quote the file: a user who can read pull requests but not the code gets a generic message
		t.Run("InvalidHiddenFromNonCodeReaders", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			owner := forgery.CreateUser(t, nil)
			reader := forgery.CreateUser(t, nil)
			org := forgery.CreateOrganisation(t, owner)
			team := forgery.CreateTeam(t, org, &forgery.CreateTeamOptions{Mode: perm.AccessModeRead, Members: []*user_model.User{reader}})
			_, err := db.GetEngine(db.DefaultContext).Where("team_id = ? AND `type` = ?", team.ID, unit_model.TypeCode).Delete(&org_model.TeamUnit{})
			require.NoError(t, err)
			repo := forgery.CreateRepository(t, org.AsUser(), &forgery.CreateRepositoryOptions{
				IsPrivate: true,
				Files:     forgery.MapFS{".gitdepo/rules.yaml": forgery.MapFile(rulesYAML("minApprovals: <b>x</b>"))},
			})
			stackCommit(t, owner, repo, repo.DefaultBranch, "change", "create", "a.txt", "a")
			pr := stackPull(t, owner, repo, repo.DefaultBranch, "change")
			stackCommit(t, owner, repo, repo.DefaultBranch, "broken", "update", ".gitdepo/rules.yaml", rulesYAML("minApprovals: <i>y</i>"))
			broken := stackPull(t, owner, repo, repo.DefaultBranch, "broken")

			for _, c := range []struct {
				user    *user_model.User
				details bool
			}{{owner, true}, {reader, false}} {
				session := loginUser(t, c.user.Name)
				token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadRepository)
				for _, p := range []struct {
					pr      *issues_model.PullRequest
					check   string
					problem string
					generic string
				}{
					{pr, "rules_file", "<b>x</b>", "rules file is invalid, which blocks merges into this branch."},
					{broken, "rules_file_change", "<i>y</i>", "changes the repository"},
				} {
					waitPullCheck(t, p.pr)
					req := NewRequestf(t, "GET", "/api/v1/repos/%s/pulls/%d/merge-check", repo.FullName(), p.pr.Index).AddTokenAuth(token)
					if !c.details {
						MakeRequest(t, req, http.StatusForbidden) // the merge check needs code read access
					} else {
						var check api.PullMergeCheck
						DecodeJSON(t, MakeRequest(t, req, http.StatusOK), &check)
						var message string
						for _, v := range check.Vetoes {
							if v.Check == p.check {
								message = v.Message
							}
						}
						assert.Contains(t, message, p.problem, p.check)
					}

					resp := session.MakeRequest(t, NewRequestf(t, "GET", "%s/pulls/%d", repo.Link(), p.pr.Index), http.StatusOK)
					body := resp.Body.String()
					assert.Equal(t, c.details, strings.Contains(body, html.EscapeString(p.problem)), c.user.Name)
					if !c.details {
						assert.Contains(t, body, p.generic)
					}
				}
			}
		})

		t.Run("Builds", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e := newRFEnv(t, "rf-builds")
			e.branch("target")
			e.setFile("target", "", ".gitdepo/rules.yaml", rulesYAML("buildsGreen: {required: [ci/build]}"))
			index := e.pr("target", "feature", "a.txt", "a")
			assert.Contains(t, e.vetoes(index), "status_checks")

			var pr api.PullRequest
			require.NoError(t, json.Unmarshal(e.do("GET", fmt.Sprintf("/pulls/%d", index), nil, http.StatusOK), &pr))
			e.do("POST", "/statuses/"+pr.Head.Sha, &api.CreateStatusOption{State: api.CommitStatusSuccess, Context: "ci/build"}, http.StatusCreated)
			assert.Empty(t, e.vetoes(index))
		})

		t.Run("HumanApprovalAndNeedsWork", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e := newRFEnv(t, "rf-checks")
			e.branch("target")
			e.setFile("target", "", ".gitdepo/rules.yaml", rulesYAML("minApprovals: 1, requireHumanApproval: true, noNeedsWork: true"))
			index := e.pr("target", "feature", "a.txt", "a")
			req := NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/user2/%s/pulls/%d/reviews", e.repo.Name, index), &api.CreatePullReviewOptions{Event: api.ReviewStateRequestChanges, Body: "no"}).AddTokenAuth(e.writer["user5"].Token)
			e.writer["user5"].Session.MakeRequest(t, req, http.StatusOK)
			e.approve("user4", index)
			vetoes := e.vetoes(index)
			assert.Contains(t, vetoes, "requested_changes")
			assert.NotContains(t, vetoes, "approvals")
		})

		// resetApprovals: always dismisses approvals on any push to the pull request
		t.Run("ResetApprovals", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e := newRFEnv(t, "rf-reset")
			e.branch("target")
			e.setFile("target", "", ".gitdepo/rules.yaml", rulesYAML("minApprovals: 1, resetApprovals: always"))
			index := e.pr("target", "feature", "a.txt", "a")
			e.approve("user4", index)
			assert.Empty(t, e.vetoes(index))

			e.setFile("feature", "", "b.txt", "b")
			assert.Eventually(t, func() bool {
				return countDismissed(e.repo.ID, index) > 0
			}, 10*time.Second, 100*time.Millisecond)
			assert.Contains(t, e.vetoes(index), "approvals")
		})

		// reviewers by path: one of the two, chosen at random, only for the matching files
		t.Run("DefaultReviewers", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e := newRFEnv(t, "rf-reviewers")
			e.branch("target")
			e.setFile("target", "", ".gitdepo/rules.yaml", `version: 1
groups:
  backend: ["@user4", "@user5"]
defaultReviewers:
  - target: target
    paths: ["docs/**"]
    reviewers: ["@@backend"]
    pick: {random: 1}
  - target: other
    reviewers: ["@user4"]
`)
			requested := func(index int64) []string {
				var pr api.PullRequest
				require.NoError(t, json.Unmarshal(e.do("GET", fmt.Sprintf("/pulls/%d", index), nil, http.StatusOK), &pr))
				var names []string
				for _, u := range pr.RequestedReviewers {
					names = append(names, u.UserName)
				}
				return names
			}
			index := e.pr("target", "code", "src/a.txt", "a")
			e.settle(index)
			assert.Empty(t, requested(index))

			index = e.pr("target", "docs", "docs/a.md", "a")
			e.settle(index)
			names := requested(index)
			require.Len(t, names, 1)
			assert.Contains(t, []string{"user4", "user5"}, names[0])

			// another push asks nobody more
			e.setFile("docs", "", "docs/b.md", "b")
			e.settle(index)
			assert.Equal(t, names, requested(index))
		})

		t.Run("Validate", func(t *testing.T) {
			defer tests.PrintCurrentTest(t)()
			e := newRFEnv(t, "rf-validate")
			validate := func(opt *api.RulesFileValidateOption, expected int) *api.RulesFileValidation {
				var res api.RulesFileValidation
				body := e.do("POST", "/rules-file/validate", opt, expected)
				if expected == http.StatusOK {
					require.NoError(t, json.Unmarshal(body, &res))
				}
				return &res
			}
			res := validate(&api.RulesFileValidateOption{Content: rulesYAML("minApprovals: 1")}, http.StatusOK)
			assert.True(t, res.Valid)
			assert.Empty(t, res.Errors)

			res = validate(&api.RulesFileValidateOption{Content: "version: 1\nbranches: [{match: main, checks: {minApprovals: 101}}]"}, http.StatusOK)
			assert.False(t, res.Valid)
			assert.Equal(t, []string{"branches[0].checks.minApprovals: must be 0 to 100"}, res.Errors)

			res = validate(&api.RulesFileValidateOption{}, http.StatusOK)
			assert.Equal(t, api.RulesFileValidation{Errors: []string{}}, *res)

			e.branch("release")
			e.setFile(e.repo.DefaultBranch, "", ".gitdepo/rules.yaml", "version: 2\n")
			res = validate(&api.RulesFileValidateOption{Ref: "release"}, http.StatusOK)
			assert.True(t, res.Found)
			assert.False(t, res.Valid)
			assert.Equal(t, e.repo.DefaultBranch, res.Branch)
			assert.Equal(t, []string{"version: must be 1"}, res.Errors)

			validate(&api.RulesFileValidateOption{Ref: "missing"}, http.StatusNotFound)

			// a reader can check, someone who can't read the code can't
			ctx := NewAPITestContext(t, "user5", e.repo.Name, auth_model.AccessTokenScopeWriteRepository)
			req := NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/"+e.repo.Name+"/rules-file/validate", &api.RulesFileValidateOption{}).AddTokenAuth(ctx.Token)
			ctx.Session.MakeRequest(t, req, http.StatusOK)
			e.do("PATCH", "", &api.EditRepoOption{Private: new(true)}, http.StatusOK)
			other := NewAPITestContext(t, "user8", e.repo.Name, auth_model.AccessTokenScopeWriteRepository)
			req = NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/"+e.repo.Name+"/rules-file/validate", &api.RulesFileValidateOption{}).AddTokenAuth(other.Token)
			other.Session.MakeRequest(t, req, http.StatusNotFound)

			// the schema is public
			resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/rules-file/schema.json"), http.StatusOK)
			assert.Equal(t, "application/schema+json", resp.Header().Get("Content-Type"))
			assert.Contains(t, resp.Body.String(), `"defaultReviewers"`)
		})
	})
}

// countDismissed counts the dismissed approvals of a pull request.
func countDismissed(repoID, index int64) int64 {
	pr := &issues_model.PullRequest{}
	has, err := db.GetEngine(db.DefaultContext).Where("base_repo_id = ? AND `index` = ?", repoID, index).Get(pr)
	if err != nil || !has {
		return 0
	}
	n, err := db.GetEngine(db.DefaultContext).Where("issue_id = ? AND type = ? AND dismissed = ?", pr.IssueID, issues_model.ReviewTypeApprove, true).Count(new(issues_model.Review))
	if err != nil {
		return 0
	}
	return n
}

// waitPullCheck waits until the conflict check of pr is done.
func waitPullCheck(t *testing.T, pr *issues_model.PullRequest) {
	t.Helper()
	require.Eventually(t, func() bool {
		p := &issues_model.PullRequest{}
		has, err := db.GetEngine(db.DefaultContext).ID(pr.ID).Get(p)
		return err == nil && has && p.Status != issues_model.PullRequestStatusChecking && !pullTaskRunning()
	}, 15*time.Second, 50*time.Millisecond)
}

// canMergeNow returns whether the merge form of a pull request page offers a merge now ("true" or "false").
func canMergeNow(t *testing.T, body string) string {
	t.Helper()
	m := regexp.MustCompile(`'canMergeNow':\s*(\w+)`).FindStringSubmatch(body)
	require.NotNil(t, m, "the page has no merge form")
	return m[1]
}
