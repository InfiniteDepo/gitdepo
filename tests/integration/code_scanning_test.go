// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	actions_model "forgejo.org/models/actions"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	codescan_model "forgejo.org/models/codescan"
	"forgejo.org/models/db"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	repo_service "forgejo.org/services/repository"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const codeScanningCommit = "65f1bf27bc3bf70f64657658635e66094edbcb4d"

func sarifUpload(t *testing.T, data []byte) string {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func sarifFixture(t *testing.T, file string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(setting.AppWorkPath, "services/codescan/testdata", file))
	require.NoError(t, err)
	return data
}

func TestCodeScanning(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	owner := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)
	reader := getUserToken(t, "user4", auth_model.AccessTokenScopeWriteRepository)
	const api1 = "/api/v1/repos/user2/repo1/code-scanning"
	semgrep, trivy := sarifFixture(t, "semgrep.sarif"), sarifFixture(t, "trivy.sarif")

	upload := func(t *testing.T, token string, body map[string]string, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := NewRequestWithJSON(t, "POST", api1+"/sarifs", body)
		if token != "" {
			req.AddTokenAuth(token)
		}
		return MakeRequest(t, req, status)
	}
	body := func(data []byte) map[string]string {
		return map[string]string{"commit_sha": codeScanningCommit, "ref": "refs/heads/master", "sarif": sarifUpload(t, data)}
	}
	do := func(t *testing.T, method, path, token string, v any, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := NewRequestWithJSON(t, method, path, v)
		if v == nil {
			req = NewRequest(t, method, path)
		}
		return MakeRequest(t, req.AddTokenAuth(token), status)
	}

	t.Run("refused uploads", func(t *testing.T) {
		upload(t, "", body(semgrep), http.StatusUnauthorized)
		upload(t, reader, body(semgrep), http.StatusForbidden)
		b := body(semgrep)
		b["ref"] = "master"
		upload(t, owner, b, http.StatusUnprocessableEntity)
		b = body(semgrep)
		b["sarif"] = base64.StdEncoding.EncodeToString(semgrep)
		upload(t, owner, b, http.StatusUnprocessableEntity)
		upload(t, owner, body([]byte(strings.Replace(string(semgrep), `"2.1.0"`, `"2.0.0"`, 1))), http.StatusUnprocessableEntity)
		b = body(semgrep)
		b["commit_sha"] = strings.Repeat("a", 40)
		resp := upload(t, owner, b, http.StatusUnprocessableEntity)
		assert.Contains(t, resp.Body.String(), "not a commit of the repository")

		req := NewRequestWithBody(t, "POST", api1+"/sarifs", strings.NewReader("{}")).AddTokenAuth(owner)
		req.ContentLength = 20 << 20
		MakeRequest(t, req, http.StatusRequestEntityTooLarge)
		assert.Zero(t, unittest.GetCount(t, &codescan_model.Analysis{}))
	})

	t.Run("job tokens", func(t *testing.T) {
		original := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47})
		t.Cleanup(func() {
			require.NoError(t, actions_model.UpdateTask(db.DefaultContext, original, "repo_id", "owner_id", "is_fork_pull_request", "token_permissions", "token_salt", "token_hash", "token_last_eight"))
		})
		job := func(perms string, fork bool) string {
			task := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47})
			task.RepoID, task.OwnerID, task.IsForkPullRequest, task.TokenPermissions = 1, 2, fork, perms
			task.GenerateToken()
			require.NoError(t, actions_model.UpdateTask(t.Context(), task, "repo_id", "owner_id", "is_fork_pull_request", "token_permissions", "token", "token_salt", "token_hash", "token_last_eight"))
			return task.Token
		}
		// RepoAccess drops read-only units on writes, so the route isn't found for a read-only token
		upload(t, job(actions_model.TokenPermissions{unit.TypeCode: perm.AccessModeRead}.Encode(), false), body(trivy), http.StatusNotFound)
		upload(t, job("", true), body(trivy), http.StatusForbidden)
		writer := job(actions_model.TokenPermissions{unit.TypeCode: perm.AccessModeWrite}.Encode(), false)
		var receipt api.CodeScanningSarifsReceipt
		DecodeJSON(t, upload(t, writer, body(trivy), http.StatusAccepted), &receipt)
		assert.NotZero(t, receipt.ID)
		assert.Contains(t, receipt.URL, "/code-scanning/alerts?ref=refs%2Fheads%2Fmaster")
		// a job token uploads, but never reads or changes the alerts
		do(t, "GET", api1+"/alerts", writer, nil, http.StatusNotFound)
		do(t, "PATCH", api1+"/alerts/1", writer, map[string]string{"state": "dismissed", "dismissed_reason": "used in tests"}, http.StatusForbidden)
	})

	since := auditSinceID(t)
	upload(t, owner, body(semgrep), http.StatusAccepted)
	e := auditOne(t, since, "repo.code_scanning.uploaded")
	assert.Contains(t, e.Data, `"new":2`)

	t.Run("alerts API", func(t *testing.T) {
		var list []*api.CodeScanningAlert
		resp := do(t, "GET", api1+"/alerts", owner, nil, http.StatusOK)
		DecodeJSON(t, resp, &list)
		require.Len(t, list, 5)
		assert.Equal(t, "5", resp.Header().Get("X-Total-Count"))
		do(t, "GET", api1+"/alerts", reader, nil, http.StatusNotFound)
		do(t, "GET", api1+"/alerts/1", reader, nil, http.StatusNotFound)

		DecodeJSON(t, do(t, "GET", api1+"/alerts?tool_name=Trivy&severity=critical", owner, nil, http.StatusOK), &list)
		require.Len(t, list, 1)
		assert.Equal(t, "CVE-2026-00001", list[0].Rule.ID)
		do(t, "GET", api1+"/alerts?state=bogus", owner, nil, http.StatusUnprocessableEntity)
		do(t, "GET", api1+"/alerts?severity=bogus", owner, nil, http.StatusUnprocessableEntity)
		// a ref is text: valid UTF-8 without control characters
		for _, ref := range []string{"refs/heads/%ff", "refs/heads/a%00b", "refs/heads/a%01", "refs/heads/" + strings.Repeat("a", 250)} {
			do(t, "GET", api1+"/alerts?ref="+ref, owner, nil, http.StatusUnprocessableEntity)
		}
		do(t, "GET", api1+"/alerts?ref=refs/heads/zweig-%C3%A4", owner, nil, http.StatusOK)
		do(t, "GET", api1+"/alerts/0", owner, nil, http.StatusNotFound)
		do(t, "GET", api1+"/alerts/99", owner, nil, http.StatusNotFound)

		// an upload no longer reporting a result fixes its alert, a re-upload brings it back as the same alert
		number := list[0].Number
		fixedTrivy := strings.ReplaceAll(string(trivy), `"ruleId": "CVE-2026-00001"`, `"ruleId": "CVE-2026-00002"`)
		require.NotEqual(t, string(trivy), fixedTrivy)
		upload(t, owner, body([]byte(fixedTrivy)), http.StatusAccepted)
		var alert api.CodeScanningAlert
		DecodeJSON(t, do(t, "GET", fmt.Sprintf("%s/alerts/%d", api1, number), owner, nil, http.StatusOK), &alert)
		assert.Equal(t, "fixed", alert.State)
		require.NotNil(t, alert.FixedCommitSHA)
		assert.Equal(t, codeScanningCommit, *alert.FixedCommitSHA)
		upload(t, owner, body(trivy), http.StatusAccepted)
		DecodeJSON(t, do(t, "GET", fmt.Sprintf("%s/alerts/%d", api1, number), owner, nil, http.StatusOK), &alert)
		assert.Equal(t, "open", alert.State)
		assert.Nil(t, alert.FixedCommitSHA)

		// open on develop, fixed there by the next analysis of develop, still open on the default branch
		b := body(trivy)
		b["ref"] = "refs/heads/develop"
		upload(t, owner, b, http.StatusAccepted)
		b["sarif"] = sarifUpload(t, []byte(fixedTrivy))
		upload(t, owner, b, http.StatusAccepted)
		DecodeJSON(t, do(t, "GET", api1+"/alerts?ref=refs/heads/develop&state=fixed", owner, nil, http.StatusOK), &list)
		require.Len(t, list, 1)
		assert.Equal(t, number, list[0].Number)
		assert.Equal(t, "fixed", list[0].State)
		// on the default branch only the renamed rule's alert is fixed
		DecodeJSON(t, do(t, "GET", api1+"/alerts?state=fixed", owner, nil, http.StatusOK), &list)
		require.Len(t, list, 1)
		assert.Equal(t, "CVE-2026-00002", list[0].Rule.ID)
		DecodeJSON(t, do(t, "GET", api1+"/alerts?tool_name=Trivy&state=open", owner, nil, http.StatusOK), &list)
		assert.Len(t, list, 3)

		path := fmt.Sprintf("%s/alerts/%d", api1, number)
		for _, bad := range []map[string]string{
			{"state": "fixed"},
			{"state": "dismissed"},
			{"state": "dismissed", "dismissed_reason": "bogus"},
			{"state": "dismissed", "dismissed_reason": "used in tests", "dismissed_comment": strings.Repeat("x", 281)},
			{"state": "open", "dismissed_reason": "used in tests"},
		} {
			do(t, "PATCH", path, owner, bad, http.StatusUnprocessableEntity)
		}
		do(t, "PATCH", path, owner, map[string]string{"state": "open"}, http.StatusConflict)
		do(t, "PATCH", path, reader, map[string]string{"state": "dismissed", "dismissed_reason": "used in tests"}, http.StatusNotFound)

		since := auditSinceID(t)
		DecodeJSON(t, do(t, "PATCH", path, owner, map[string]string{"state": "dismissed", "dismissed_reason": "used in tests", "dismissed_comment": "fixture"}, http.StatusOK), &alert)
		assert.Equal(t, "dismissed", alert.State)
		require.NotNil(t, alert.DismissedReason)
		assert.Equal(t, "used in tests", *alert.DismissedReason)
		require.NotNil(t, alert.DismissedBy)
		assert.Equal(t, "user2", alert.DismissedBy.UserName)
		e := auditOne(t, since, "repo.code_scanning_alert.dismissed")
		assert.Contains(t, e.Data, `"reason":"used_in_tests"`)

		// a dismissed alert stays dismissed when it is reported again
		upload(t, owner, body(trivy), http.StatusAccepted)
		DecodeJSON(t, do(t, "GET", path, owner, nil, http.StatusOK), &alert)
		assert.Equal(t, "dismissed", alert.State)

		since = auditSinceID(t)
		DecodeJSON(t, do(t, "PATCH", path, owner, map[string]string{"state": "open"}, http.StatusOK), &alert)
		assert.Equal(t, "open", alert.State)
		auditOne(t, since, "repo.code_scanning_alert.reopened")
	})

	t.Run("pages", func(t *testing.T) {
		session := loginUser(t, "user2")
		resp := session.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1"), http.StatusOK)
		assert.Contains(t, resp.Body.String(), `href="/user2/repo1/security/code-scanning"`)

		session.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/security/code-scanning?ref=refs/heads/%ff"), http.StatusOK) // no ref name: the default branch
		resp = session.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/security/code-scanning?tool=Trivy"), http.StatusOK)
		doc := NewHTMLParser(t, resp.Body)
		assert.Equal(t, 3, doc.Find(".repo-code-scanning-table .repo-security-row:not(.repo-security-head)").Length())

		var alert codescan_model.Alert
		has, err := db.GetEngine(t.Context()).Where("repo_id = 1 AND rule_id = ?", "DS002").Get(&alert)
		require.NoError(t, err)
		require.True(t, has)
		page := fmt.Sprintf("/user2/repo1/security/code-scanning/%d", alert.Index)
		resp = session.MakeRequest(t, NewRequest(t, "GET", page), http.StatusOK)
		href, _ := NewHTMLParser(t, resp.Body).Find("#alert-location").Attr("href")
		assert.Equal(t, fmt.Sprintf("/user2/repo1/src/commit/%s/%s#L%d", codeScanningCommit, alert.Path, alert.StartLine), href)

		other := loginUser(t, "user4")
		other.MakeRequest(t, NewRequest(t, "GET", "/user2/repo1/security/code-scanning"), http.StatusNotFound)
		other.MakeRequest(t, NewRequest(t, "GET", page), http.StatusNotFound)
		other.MakeRequest(t, NewRequestWithValues(t, "POST", page+"/dismiss", map[string]string{"reason": "wont_fix"}), http.StatusNotFound)

		state := func() string {
			return unittest.AssertExistsAndLoadBean(t, &codescan_model.Alert{ID: alert.ID}).State
		}
		session.MakeRequest(t, NewRequestWithValues(t, "POST", page+"/dismiss", map[string]string{"reason": "bogus"}), http.StatusSeeOther)
		assert.Equal(t, "open", state())
		session.MakeRequest(t, NewRequestWithValues(t, "POST", page+"/dismiss", map[string]string{"reason": "wont_fix", "comment": "base image"}), http.StatusSeeOther)
		assert.Equal(t, "dismissed", state())
		resp = session.MakeRequest(t, NewRequest(t, "GET", page), http.StatusOK)
		assert.Contains(t, NewHTMLParser(t, resp.Body).Find("#alert-dismissed-note").Text(), "base image")
		session.MakeRequest(t, NewRequest(t, "POST", page+"/reopen"), http.StatusSeeOther)
		assert.Equal(t, "open", state())
	})
}

// Who reaches the code scanning alerts of a private repository and of a repository in a project, on every mount, and
// what a repository delete leaves behind.
func TestCodeScanningAccess(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		sys := audit_model.WithSystem(db.DefaultContext, "test")
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		priv := depNewRepo(t, user2, user2, "scanned", true, 0)
		owner := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)
		semgrep := sarifFixture(t, "semgrep.sarif")
		apiPriv := "/api/v1/repos/user2/scanned/code-scanning"
		do := func(t *testing.T, method, path, token string, v any, status int) *httptest.ResponseRecorder {
			t.Helper()
			req := NewRequest(t, method, path)
			if v != nil {
				req = NewRequestWithJSON(t, method, path, v)
			}
			return MakeRequest(t, req.AddTokenAuth(token), status)
		}
		upload := func(t *testing.T, base, token, commit, ref string, status int) {
			t.Helper()
			do(t, "POST", base+"/sarifs", token, map[string]string{"commit_sha": commit, "ref": ref, "sarif": sarifUpload(t, semgrep)}, status)
		}
		head := headOf(t, priv)
		upload(t, apiPriv, owner, head, "refs/heads/main", http.StatusAccepted)

		t.Run("refs and commits", func(t *testing.T) {
			upload(t, apiPriv, owner, head, "refs/heads/missing", http.StatusUnprocessableEntity)
			upload(t, apiPriv, owner, head, "refs/pull/1/merge", http.StatusUnprocessableEntity)
			upload(t, apiPriv, owner, head, "refs/heads/ma\u0001in", http.StatusUnprocessableEntity)
			upload(t, apiPriv, owner, head, "refs/heads/main\u0085", http.StatusUnprocessableEntity)
			// a commit of the repository that the ref doesn't hold
			upload(t, "/api/v1/repos/user2/repo1/code-scanning", owner, "985f0301dba5e7b34be866819cd15ad3d8f508ee", "refs/heads/master", http.StatusUnprocessableEntity)
		})

		t.Run("tokens", func(t *testing.T) {
			session := loginUser(t, "user2")
			publicOnly := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopePublicOnly, auth_model.AccessTokenScopeWriteRepository)
			do(t, "GET", apiPriv+"/alerts", publicOnly, nil, http.StatusNotFound)
			upload(t, apiPriv, publicOnly, head, "refs/heads/main", http.StatusNotFound)

			scope, err := auth_model.AccessTokenScope("write:repository").Normalize()
			require.NoError(t, err)
			other := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
			specific := &auth_model.AccessToken{Name: "codescan-specific", UID: user2.ID, Scope: scope}
			resourceRepos := []*auth_model.AccessTokenResourceRepo{{RepoID: other.ID}}
			require.NoError(t, auth_model.NewAccessToken(sys, specific, resourceRepos))
			do(t, "GET", apiPriv+"/alerts", specific.Token, nil, http.StatusNotFound)
			upload(t, apiPriv, specific.Token, head, "refs/heads/main", http.StatusNotFound)

			readOnly := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadRepository)
			do(t, "GET", apiPriv+"/alerts", readOnly, nil, http.StatusOK)
			upload(t, apiPriv, readOnly, head, "refs/heads/main", http.StatusForbidden)
		})

		t.Run("job token of another ref", func(t *testing.T) {
			original := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47})
			t.Cleanup(func() {
				require.NoError(t, actions_model.UpdateTask(db.DefaultContext, original, "repo_id", "owner_id", "is_fork_pull_request", "token_permissions", "token_salt", "token_hash", "token_last_eight"))
			})
			task := unittest.AssertExistsAndLoadBean(t, &actions_model.ActionTask{ID: 47})
			task.RepoID, task.OwnerID, task.IsForkPullRequest = priv.ID, priv.OwnerID, false
			task.TokenPermissions = actions_model.TokenPermissions{unit.TypeCode: perm.AccessModeWrite}.Encode()
			task.GenerateToken()
			require.NoError(t, actions_model.UpdateTask(t.Context(), task, "repo_id", "owner_id", "is_fork_pull_request", "token_permissions", "token", "token_salt", "token_hash", "token_last_eight"))
			// the run of task 47 is of refs/heads/master
			resp := do(t, "POST", apiPriv+"/sarifs", task.Token, map[string]string{"commit_sha": head, "ref": "refs/heads/main", "sarif": sarifUpload(t, semgrep)}, http.StatusUnprocessableEntity)
			assert.Contains(t, resp.Body.String(), "ref of its run")
		})

		t.Run("auditor", func(t *testing.T) {
			_, err := db.GetEngine(t.Context()).Exec("UPDATE `user` SET is_auditor = ? WHERE id = 8", true)
			require.NoError(t, err)
			defer func() {
				_, err := db.GetEngine(t.Context()).Exec("UPDATE `user` SET is_auditor = ? WHERE id = 8", false)
				require.NoError(t, err)
			}()
			auditor := getUserToken(t, "user8", auth_model.AccessTokenScopeWriteRepository)
			do(t, "GET", apiPriv+"/alerts/1", auditor, nil, http.StatusOK)
			do(t, "PATCH", apiPriv+"/alerts/1", auditor, map[string]string{"state": "dismissed", "dismissed_reason": "used in tests"}, http.StatusNotFound)
			upload(t, apiPriv, auditor, head, "refs/heads/main", http.StatusNotFound)
			removeCodeUnit(t, priv.ID)
			do(t, "GET", apiPriv+"/alerts", auditor, nil, http.StatusNotFound)
		})

		t.Run("code unit off", func(t *testing.T) {
			removeCodeUnit(t, priv.ID)
			do(t, "GET", apiPriv+"/alerts", owner, nil, http.StatusNotFound)
			upload(t, apiPriv, owner, head, "refs/heads/main", http.StatusNotFound)
		})

		t.Run("archived", func(t *testing.T) {
			require.NoError(t, repo_service.SetArchiveRepoState(sys, priv, true))
			defer func() { require.NoError(t, repo_service.SetArchiveRepoState(sys, priv, false)) }()
			upload(t, apiPriv, owner, head, "refs/heads/main", http.StatusLocked)
			do(t, "PATCH", apiPriv+"/alerts/1", owner, map[string]string{"state": "dismissed", "dismissed_reason": "used in tests"}, http.StatusLocked)
			do(t, "GET", apiPriv+"/alerts/1", owner, nil, http.StatusOK)
		})

		t.Run("project and ID mounts", func(t *testing.T) {
			group, err := repo_model.CreateRepoGroup(sys, org3, "scan-proj", "")
			require.NoError(t, err)
			leaf := depNewRepo(t, org3, user2, "leaf", true, group.ID)
			for i, base := range []string{"/api/v1/repos/org3/scan-proj/leaf/-/code-scanning", fmt.Sprintf("/api/v1/repositories/%d/code-scanning", leaf.ID)} {
				if i == 0 {
					upload(t, base, owner, headOf(t, leaf), "refs/heads/main", http.StatusAccepted)
				}
				var list []*api.CodeScanningAlert
				DecodeJSON(t, do(t, "GET", base+"/alerts", owner, nil, http.StatusOK), &list)
				require.Len(t, list, 2)
				assert.Contains(t, list[0].HTMLURL, "/org3/scan-proj/leaf/security/code-scanning/2")
			}
			// the root path of the leaf's name is another repository
			do(t, "GET", "/api/v1/repos/org3/leaf/code-scanning/alerts", owner, nil, http.StatusNotFound)
		})

		t.Run("delete", func(t *testing.T) {
			require.NoError(t, repo_service.DeleteRepositoryDirectly(sys, priv.ID, repo_service.DeleteRepositoryOpts{}))
			for _, bean := range []any{&codescan_model.Analysis{RepoID: priv.ID}, &codescan_model.Alert{RepoID: priv.ID}, &codescan_model.Instance{RepoID: priv.ID}} {
				unittest.AssertNotExistsBean(t, bean)
			}
			has, err := db.GetEngine(t.Context()).Table("code_scanning_alert_index").Where("group_id = ?", priv.ID).Exist()
			require.NoError(t, err)
			assert.False(t, has)
		})
	})
}
