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
	"os"
	"path/filepath"
	"strings"
	"testing"

	actions_model "forgejo.org/models/actions"
	auth_model "forgejo.org/models/auth"
	codescan_model "forgejo.org/models/codescan"
	"forgejo.org/models/db"
	"forgejo.org/models/perm"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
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

	upload(t, owner, body(semgrep), http.StatusAccepted)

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
