// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMCPWrite(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	auditFresh(t)

	const repo = "user2/repo2" // private
	writeAll := []auth_model.AccessTokenScope{auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteIssue}
	owner := getUserToken(t, "user2", writeAll...)
	reader := getUserToken(t, "user4", writeAll...)   // a read collaborator, with write scopes
	approver := getUserToken(t, "user5", writeAll...) // a write collaborator, no code owner
	admin := getUserToken(t, "user1", writeAll...)    // the code owner
	hasPulls := true
	MakeRequest(t, NewRequestWithJSON(t, "PATCH", "/api/v1/repos/"+repo, &api.EditRepoOption{HasPullRequests: &hasPulls}).AddTokenAuth(owner), http.StatusOK)
	for name, perm := range map[string]string{"user4": "read", "user5": "write"} {
		MakeRequest(t, NewRequestWithJSON(t, "PUT", "/api/v1/repos/"+repo+"/collaborators/"+name, &api.AddCollaboratorOption{Permission: &perm}).AddTokenAuth(owner), http.StatusNoContent)
	}
	ws := mcpSession(t, "Bearer "+owner)
	call := func(t *testing.T, tool string, args map[string]any) map[string]any {
		t.Helper()
		args["repo"] = repo
		out, errText := mcpCall(t, ws, tool, args)
		require.Empty(t, errText, tool)
		return out
	}

	// the owner's flow: a branch, a commit, a tag, a pull request with a comment, a task and a build status
	var sha string
	var number, taskID float64
	t.Run("writer", func(t *testing.T) {
		call(t, "git_branch_create", map[string]any{"name": "mcp-b", "from": "master"})
		text := "hello\n"
		out := call(t, "git_commit_create", map[string]any{"branch": "mcp-b", "message": "add files", "files": []map[string]any{
			{"operation": "create", "path": "mcp/a.txt", "content": text},
			{"operation": "create", "path": "mcp/b.bin", "content_base64": base64.StdEncoding.EncodeToString([]byte{0, 1, 2})},
		}})
		sha = out["commit"].(map[string]any)["sha"].(string)
		resp := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/"+repo+"/raw/mcp/a.txt?ref=mcp-b").AddTokenAuth(owner), http.StatusOK)
		assert.Equal(t, text, resp.Body.String())

		call(t, "git_tag_create", map[string]any{"name": "mcp-tag", "target": "mcp-b"})
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/"+repo+"/tags/mcp-tag").AddTokenAuth(owner), http.StatusOK)

		out = call(t, "pr_create", map[string]any{"head": "mcp-b", "base": "master", "title": "from MCP"})
		number = out["number"].(float64)
		out = call(t, "pr_update", map[string]any{"number": number, "title": "from MCP, edited"})
		assert.Equal(t, "from MCP, edited", out["title"])
		call(t, "pr_comment", map[string]any{"number": number, "body": "a comment"})
		out = call(t, "pr_task_create", map[string]any{"number": number, "content": "check the docs"})
		taskID = out["id"].(float64)
		out = call(t, "pr_task_resolve", map[string]any{"number": number, "task_id": taskID})
		assert.Equal(t, "done", out["status"])
		out = call(t, "build_status_set", map[string]any{"sha": sha, "state": "success", "context": "ci/mcp"})
		assert.Equal(t, "success", out["status"])

		call(t, "git_branch_create", map[string]any{"name": "mcp-gone", "from": "master"})
		call(t, "git_branch_delete", map[string]any{"name": "mcp-gone"})
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/"+repo+"/branches/mcp-gone").AddTokenAuth(owner), http.StatusNotFound)
	})

	// a reader fails exactly as the API does: the same request with the same token, and the same status
	t.Run("reader", func(t *testing.T) {
		rs := mcpSession(t, "Bearer "+reader)
		pull := fmt.Sprintf("/api/v1/repos/%s/pulls/%d", repo, int(number))
		for _, p := range []struct {
			tool   string
			args   map[string]any
			method string
			api    string
			body   any
		}{
			{"git_branch_create", map[string]any{"name": "r"}, "POST", "/branches", map[string]string{"new_branch_name": "r"}},
			{"git_branch_delete", map[string]any{"name": "mcp-b"}, "DELETE", "/branches/mcp-b", nil},
			{"git_commit_create", map[string]any{"message": "m", "files": []map[string]any{{"operation": "create", "path": "r.txt", "content": "r"}}}, "POST", "/contents", map[string]any{"message": "m", "files": []map[string]string{{"operation": "create", "path": "r.txt", "content": "cg=="}}}},
			{"git_tag_create", map[string]any{"name": "r"}, "POST", "/tags", map[string]string{"tag_name": "r"}},
			{"pr_create", map[string]any{"head": "mcp-b", "title": "r"}, "POST", "/pulls", map[string]string{"head": "mcp-b", "base": "master", "title": "r"}},
			{"pr_update", map[string]any{"number": number, "title": "r"}, "PATCH", pull, map[string]string{"title": "r"}},
			{"pr_merge", map[string]any{"number": number, "head_commit_id": sha}, "POST", pull + "/merge", map[string]string{"Do": "merge", "head_commit_id": sha}},
			{"pr_task_resolve", map[string]any{"number": number, "task_id": taskID}, "PATCH", fmt.Sprintf("%s/tasks/%d", pull, int(taskID)), map[string]string{"status": "done"}},
			{"build_status_set", map[string]any{"sha": sha, "state": "failure"}, "POST", "/statuses/" + sha, map[string]string{"state": "failure"}},
		} {
			path := p.api
			if !strings.HasPrefix(path, "/api/") {
				path = "/api/v1/repos/" + repo + path
			}
			var req *RequestWrapper
			if p.body != nil {
				req = NewRequestWithJSON(t, p.method, path, p.body)
			} else {
				req = NewRequest(t, p.method, path)
			}
			resp := MakeRequest(t, req.AddTokenAuth(reader), NoExpectedStatus)
			require.GreaterOrEqual(t, resp.Code, 400, "%s: the API allowed the reader", p.tool)
			p.args["repo"] = repo
			out, errText := mcpCall(t, rs, p.tool, p.args)
			assert.Nil(t, out, p.tool)
			assert.True(t, strings.HasPrefix(errText, fmt.Sprintf("%d ", resp.Code)), "%s: %q, the API answered %d", p.tool, errText, resp.Code)
		}
		// the API lets a reader comment and add tasks (as on the web: like commenting, it needs read access); so does MCP
		out, errText := mcpCall(t, rs, "pr_comment", map[string]any{"repo": repo, "number": number, "body": "a reader's comment"})
		require.Empty(t, errText)
		assert.Equal(t, "a reader's comment", out["body"])
		out, errText = mcpCall(t, rs, "pr_task_create", map[string]any{"repo": repo, "number": number, "content": "a reader's task"})
		require.Empty(t, errText)
		assert.Equal(t, "open", out["status"])
	})

	t.Run("merge follows branch protection, approvals and CODEOWNERS", func(t *testing.T) {
		call(t, "git_commit_create", map[string]any{"branch": "master", "message": "owners", "files": []map[string]any{
			{"operation": "create", "path": "CODEOWNERS", "content": "mcp/.* @user1\n"},
		}})
		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/"+repo+"/branch_protections", &api.CreateBranchProtectionOption{
			RuleName:          "master",
			RequiredApprovals: 1,
			ApprovalRules:     []*api.ApprovalRule{{Name: "owners", RequiredCount: 1, RequireCodeOwners: true}},
		}).AddTokenAuth(owner), http.StatusCreated)
		pull := fmt.Sprintf("/api/v1/repos/%s/pulls/%d", repo, int(number))
		merge := func(t *testing.T, want int) {
			t.Helper()
			// the API refuses the same merge with the same status
			if want != http.StatusOK {
				MakeRequest(t, NewRequestWithJSON(t, "POST", pull+"/merge", map[string]string{"Do": "merge", "head_commit_id": sha}).AddTokenAuth(owner), want)
			}
			out, errText := mcpCall(t, ws, "pr_merge", map[string]any{"repo": repo, "number": number, "head_commit_id": sha})
			if want == http.StatusOK {
				require.Empty(t, errText)
				assert.NotNil(t, out)
				return
			}
			assert.True(t, strings.HasPrefix(errText, fmt.Sprintf("%d ", want)), errText)
		}
		merge(t, http.StatusMethodNotAllowed) // no approval

		_, errText := mcpCall(t, mcpSession(t, "Bearer "+approver), "pr_review", map[string]any{"repo": repo, "number": number, "event": "approve", "commit_id": sha})
		require.Empty(t, errText)
		merge(t, http.StatusMethodNotAllowed) // approved, but not by the code owner of mcp/

		_, errText = mcpCall(t, mcpSession(t, "Bearer "+admin), "pr_review", map[string]any{"repo": repo, "number": number, "event": "approve", "commit_id": sha})
		require.Empty(t, errText)

		// a merge names the head it checked: without one, or with another, nothing is merged
		_, errText = mcpCall(t, ws, "pr_merge", map[string]any{"repo": repo, "number": number})
		assert.Equal(t, "head_commit_id is required: the head you checked", errText)
		master := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/"+repo+"/branches/master").AddTokenAuth(owner), http.StatusOK)
		var branch api.Branch
		DecodeJSON(t, master, &branch)
		_, errText = mcpCall(t, ws, "pr_merge", map[string]any{"repo": repo, "number": number, "head_commit_id": branch.Commit.ID})
		assert.NotEmpty(t, errText)
		resp := MakeRequest(t, NewRequest(t, "GET", pull).AddTokenAuth(owner), http.StatusOK)
		assert.Contains(t, resp.Body.String(), `"merged":false`)

		merge(t, http.StatusOK)
		resp = MakeRequest(t, NewRequest(t, "GET", pull).AddTokenAuth(owner), http.StatusOK)
		assert.Contains(t, resp.Body.String(), `"merged":true`)
	})

	t.Run("merge follows the rules file of the target branch", func(t *testing.T) {
		// rf-base has no branch protection: only its .gitdepo/rules.yaml asks for two approvals
		call(t, "git_commit_create", map[string]any{"branch": "master", "new_branch": "rf-base", "message": "rules", "files": []map[string]any{
			{"operation": "create", "path": ".gitdepo/rules.yaml", "content": "version: 1\nbranches:\n  - match: \"rf-base\"\n    checks: {minApprovals: 2}\n"},
		}})
		out := call(t, "git_commit_create", map[string]any{"branch": "rf-base", "new_branch": "rf-head", "message": "change", "files": []map[string]any{
			{"operation": "create", "path": "rf.txt", "content": "rf\n"},
		}})
		head := out["commit"].(map[string]any)["sha"].(string)
		out = call(t, "pr_create", map[string]any{"head": "rf-head", "base": "rf-base", "title": "rules file"})
		n := out["number"].(float64)
		pull := fmt.Sprintf("/api/v1/repos/%s/pulls/%d", repo, int(n))

		refused := func(t *testing.T) {
			t.Helper()
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", pull+"/merge", map[string]string{"Do": "merge", "head_commit_id": head}).AddTokenAuth(owner), NoExpectedStatus)
			require.GreaterOrEqual(t, resp.Code, 400)
			_, errText := mcpCall(t, ws, "pr_merge", map[string]any{"repo": repo, "number": n, "head_commit_id": head})
			assert.True(t, strings.HasPrefix(errText, fmt.Sprintf("%d ", resp.Code)), "%q, the API answered %d", errText, resp.Code)
		}
		refused(t) // no approval
		_, errText := mcpCall(t, mcpSession(t, "Bearer "+approver), "pr_review", map[string]any{"repo": repo, "number": n, "event": "approve", "commit_id": head})
		require.Empty(t, errText)
		refused(t) // one of two
		out = call(t, "pr_merge_check", map[string]any{"number": n})
		assert.Contains(t, fmt.Sprint(out), "approval")

		_, errText = mcpCall(t, mcpSession(t, "Bearer "+admin), "pr_review", map[string]any{"repo": repo, "number": n, "event": "approve", "commit_id": head})
		require.Empty(t, errText)
		call(t, "pr_merge", map[string]any{"number": n, "head_commit_id": head})
		resp := MakeRequest(t, NewRequest(t, "GET", pull).AddTokenAuth(owner), http.StatusOK)
		assert.Contains(t, resp.Body.String(), `"merged":true`)
	})

	t.Run("rules file validation", func(t *testing.T) {
		out := call(t, "rules_file_validate", map[string]any{"content": "version: 1\nbranches:\n  - match: main\n    checks: {minApprovals: 1}\n"})
		assert.Equal(t, true, out["valid"])
		out = call(t, "rules_file_validate", map[string]any{"content": "version: 1\nbranches:\n  - match: main\n    checks: {minApprovals: lots}\n"})
		assert.Equal(t, false, out["valid"])
		assert.NotEmpty(t, out["errors"])
		out = call(t, "rules_file_validate", map[string]any{"ref": "rf-base"})
		assert.Equal(t, true, out["valid"])
		assert.Equal(t, "rf-base", out["branch"])

		// it reads: a reader may check, someone who can't read the repository can't, as in the API
		out, errText := mcpCall(t, mcpSession(t, "Bearer "+reader), "rules_file_validate", map[string]any{"repo": repo, "ref": "rf-base"})
		require.Empty(t, errText)
		assert.Equal(t, true, out["found"])
		outsider := getUserToken(t, "user8", writeAll...)
		MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/repos/"+repo+"/rules-file/validate", map[string]string{"ref": "rf-base"}).AddTokenAuth(outsider), http.StatusNotFound)
		_, errText = mcpCall(t, mcpSession(t, "Bearer "+outsider), "rules_file_validate", map[string]any{"repo": repo, "ref": "rf-base"})
		assert.True(t, strings.HasPrefix(errText, "404 "), errText)

		// and works in read-only maintenance mode, like the API
		defer setMaintenance(t, setting.MaintenanceReadOnly, time.Time{})()
		out = call(t, "rules_file_validate", map[string]any{"ref": "rf-base"})
		assert.Equal(t, true, out["valid"])
	})

	t.Run("commit paths and operations", func(t *testing.T) {
		for _, f := range []map[string]any{
			{"operation": "create", "path": "/abs.txt", "content": "x"},
			{"operation": "create", "path": "a/../../escape.txt", "content": "x"},
			{"operation": "rename", "path": "a.txt", "content": "x"},
		} {
			_, errText := mcpCall(t, ws, "git_commit_create", map[string]any{"repo": repo, "branch": "master", "new_branch": "bad-path", "message": "m", "files": []map[string]any{f}})
			assert.NotEmpty(t, errText, f)
			assert.NotContains(t, errText, "500", f)
		}
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/"+repo+"/branches/bad-path").AddTokenAuth(owner), http.StatusNotFound)
	})

	t.Run("commit caps", func(t *testing.T) {
		files := func(n, size int) []map[string]any {
			fs := make([]map[string]any, n)
			for i := range fs {
				fs[i] = map[string]any{"operation": "create", "path": fmt.Sprintf("caps/%d.txt", i), "content_base64": base64.StdEncoding.EncodeToString(make([]byte, size))}
			}
			return fs
		}
		commit := func(fs []map[string]any) string {
			_, errText := mcpCall(t, ws, "git_commit_create", map[string]any{"repo": repo, "new_branch": "caps", "branch": "master", "message": "caps", "files": fs})
			return errText
		}
		assert.Contains(t, commit(files(101, 1)), "1 to 100 files")
		assert.Contains(t, commit(nil), "1 to 100 files")
		over := files(100, 10<<20/100)
		over[0]["content_base64"] = base64.StdEncoding.EncodeToString(make([]byte, 10<<20/100+10<<20%100+1))
		assert.Contains(t, commit(over), "at most 10 MiB")
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/"+repo+"/branches/caps").AddTokenAuth(owner), http.StatusNotFound)

		exact := files(100, 10<<20/100)
		exact[0]["content_base64"] = base64.StdEncoding.EncodeToString(make([]byte, 10<<20/100+10<<20%100))
		assert.Empty(t, commit(exact))
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/"+repo+"/branches/caps").AddTokenAuth(owner), http.StatusOK)
	})

	t.Run("a write never follows a redirect", func(t *testing.T) {
		before := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/repo1/branches?limit=50").AddTokenAuth(owner), http.StatusOK).Body.String()
		_, errText := mcpCall(t, ws, "git_branch_create", map[string]any{"repo": "user2/oldrepo1", "name": "mcp-moved"})
		assert.Contains(t, errText, "renamed or moved")
		after := MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/repo1/branches?limit=50").AddTokenAuth(owner), http.StatusOK).Body.String()
		assert.Equal(t, before, after)
	})
	t.Run("audit", func(t *testing.T) {
		auditFresh(t)
		since := auditMaxID(t)
		call(t, "git_branch_create", map[string]any{"name": "mcp-audit"})
		e := auditActivity(t, since, "activity.mcp.tool")
		assert.Equal(t, audit_model.CredentialAccessToken, e.CredentialType)
		assert.EqualValues(t, 2, e.ActorID)
		assert.EqualValues(t, 2, e.RepoID)
		assert.Equal(t, map[string]any{"tool": "git_branch_create", "status": float64(200), "target": "repo"}, auditData(t, e))
		// the API records its own write, with the same credential
		w := auditActivity(t, since, "activity.api.write")
		assert.Equal(t, e.CredentialID, w.CredentialID)
		assert.EqualValues(t, 2, w.RepoID)
	})

	t.Run("read-only maintenance refuses writes", func(t *testing.T) {
		defer setMaintenance(t, setting.MaintenanceReadOnly, time.Time{})()
		_, errText := mcpCall(t, ws, "git_branch_create", map[string]any{"repo": repo, "name": "mcp-ro"})
		assert.Contains(t, errText, "read-only maintenance mode: writes are refused")
		_, errText = mcpCall(t, ws, "pr_comment", map[string]any{"repo": repo, "number": number, "body": "ro"})
		assert.Contains(t, errText, "read-only maintenance mode")
		_, errText = mcpCall(t, ws, "git_repo_get", map[string]any{"repo": repo})
		assert.Empty(t, errText)
	})

	t.Run("scopes filter the write tools", func(t *testing.T) {
		write := []string{"git_branch_create", "git_branch_delete", "git_commit_create", "git_tag_create", "pr_create", "pr_update", "pr_review", "pr_merge", "pr_task_create", "pr_task_resolve", "build_status_set"}
		all := mcpTools(t, ws)
		assert.Subset(t, all, append(write, "pr_comment", "pr_tasks_list"))

		read := mcpTools(t, mcpSession(t, "Bearer "+getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository, auth_model.AccessTokenScopeReadIssue)))
		for _, name := range append(write, "pr_comment") {
			assert.NotContains(t, read, name)
		}
		// write:repository without write:issue: no comments
		repoOnly := mcpTools(t, mcpSession(t, "Bearer "+getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)))
		assert.Subset(t, repoOnly, write)
		assert.NotContains(t, repoOnly, "pr_comment")
	})

	t.Run("token only, no cookies", func(t *testing.T) {
		// a browser's session cookie is no credential for MCP, whatever its origin
		session := loginUser(t, "user2")
		req := NewRequestWithBody(t, "POST", "/api/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"git_branch_create","arguments":{"repo":"user2/repo2","name":"csrf"}}}`,
		))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Origin", "https://attacker.example")
		session.MakeRequest(t, req, http.StatusUnauthorized)
		MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/"+repo+"/branches/csrf").AddTokenAuth(owner), http.StatusNotFound)
	})
}
