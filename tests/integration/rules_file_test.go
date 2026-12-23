// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/modules/json"
	api "forgejo.org/modules/structs"
	"forgejo.org/services/forms"
	"forgejo.org/tests"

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
			assert.Contains(t, vetoes["rules_file"], ".gitdepo/rules.yaml of the branch target is invalid")
			e.merge(index, true, http.StatusMethodNotAllowed)

			resp := e.owner.Session.MakeRequest(t, NewRequestf(t, "GET", "/user2/%s/pulls/%d", e.repo.Name, index), http.StatusOK)
			doc := NewHTMLParser(t, resp.Body)
			assert.Contains(t, doc.Find(".merge.box .rules-file-errors").Text(), "is invalid")
			assert.Contains(t, doc.Find("ul.rules-file-errors li").Text(), "<b>x</b>", "shown as text")
			assert.Equal(t, 0, doc.Find("ul.rules-file-errors b").Length())

			// fixing the file on the target branch unblocks it
			e.setFile("target", "", ".gitdepo/rules.yaml", rulesYAML("minApprovals: 0"))
			assert.Empty(t, e.vetoes(index))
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
