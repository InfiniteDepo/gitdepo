// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	snippet_model "forgejo.org/models/snippet"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	org_service "forgejo.org/services/org"
	snippet_service "forgejo.org/services/snippet"
	user_service "forgejo.org/services/user"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// createSnippet creates a snippet on the web and returns its link.
func createSnippet(t *testing.T, session *TestSession, owner int64, title, visibility string, files ...string) string {
	t.Helper()
	values := url.Values{"owner": {strconv.FormatInt(owner, 10)}, "title": {title}, "visibility": {visibility}}
	for i := 0; i < len(files); i += 2 {
		values.Add("file_name", files[i])
		values.Add("file_content", files[i+1])
	}
	resp := session.MakeRequest(t, NewRequestWithURLValues(t, "POST", "/-/snippets/new", values), http.StatusSeeOther)
	return resp.Header().Get("Location")
}

// snippetHead is the commit of the snippet's branch, "" when it has none.
func snippetHead(t *testing.T, s *snippet_model.Snippet) string {
	t.Helper()
	rev, err := snippet_service.OpenRevision(t.Context(), s, "")
	if git.IsErrNotExist(err) {
		return ""
	}
	require.NoError(t, err)
	defer rev.Close()
	return rev.Commit.ID.String()
}

// editSnippet posts the edit form on the snippet's current revision.
func editSnippet(t *testing.T, session *TestSession, link string, values url.Values, status int) *httptest.ResponseRecorder {
	t.Helper()
	values.Set("last_commit", snippetHead(t, snippetByLink(t, link)))
	return session.MakeRequest(t, NewRequestWithURLValues(t, "POST", link+"/edit", values), status)
}

func snippetByLink(t *testing.T, link string) *snippet_model.Snippet {
	t.Helper()
	id, err := strconv.ParseInt(link[strings.LastIndex(link, "/")+1:], 10, 64)
	require.NoError(t, err)
	return unittest.AssertExistsAndLoadBean(t, &snippet_model.Snippet{ID: id})
}

func TestSnippetWeb(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	owner := loginUser(t, "user2")
	other := loginUser(t, "user4")

	link := createSnippet(t, owner, 2, "Deploy helper", "private", "run.sh", "echo hello\n", "notes.md", "# Notes\n")
	assert.True(t, strings.HasPrefix(link, "/user2/-/snippets/"), link)
	s := snippetByLink(t, link)
	assert.Equal(t, snippet_model.VisibilityPrivate, s.Visibility)

	t.Run("view and raw", func(t *testing.T) {
		body := owner.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK).Body.String()
		assert.Contains(t, body, "run.sh")
		assert.Contains(t, body, "notes.md")
		assert.Contains(t, body, "hello")
		assert.Contains(t, body, "/user2/-/snippets/"+strconv.FormatInt(s.ID, 10)+".git")
		resp := owner.MakeRequest(t, NewRequest(t, "GET", link+"/raw/main/run.sh"), http.StatusOK)
		assert.Equal(t, "echo hello\n", resp.Body.String())
		owner.MakeRequest(t, NewRequest(t, "GET", link+"/raw/main/missing.sh"), http.StatusNotFound)
		body = owner.MakeRequest(t, NewRequest(t, "GET", link+"/edit"), http.StatusOK).Body.String()
		assert.Contains(t, body, "echo hello")
		assert.Contains(t, owner.MakeRequest(t, NewRequest(t, "GET", "/-/snippets/new"), http.StatusOK).Body.String(), `name="file_content"`)
		MakeRequest(t, NewRequest(t, "GET", "/-/snippets/new"), http.StatusSeeOther) // sign in first
	})

	t.Run("private is hidden", func(t *testing.T) {
		other.MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)
		other.MakeRequest(t, NewRequest(t, "GET", link+"/raw/main/run.sh"), http.StatusNotFound)
		other.MakeRequest(t, NewRequest(t, "GET", link+"/revisions"), http.StatusNotFound)
		other.MakeRequest(t, NewRequest(t, "GET", link+"/revisions/"+snippetHead(t, s)), http.StatusNotFound)
		MakeRequest(t, NewRequest(t, "GET", link+"/revisions/"+snippetHead(t, s)), http.StatusNotFound)
		MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)
		assert.NotContains(t, other.MakeRequest(t, NewRequest(t, "GET", "/explore/snippets"), http.StatusOK).Body.String(), link)
		other.MakeRequest(t, NewRequestWithValues(t, "POST", link+"/edit", map[string]string{"title": "x"}), http.StatusNotFound)
	})

	t.Run("profile tab only with visible snippets", func(t *testing.T) {
		tab := `href="/user2/-/snippets"`
		assert.Contains(t, owner.MakeRequest(t, NewRequest(t, "GET", "/user2"), http.StatusOK).Body.String(), tab)
		assert.NotContains(t, other.MakeRequest(t, NewRequest(t, "GET", "/user2"), http.StatusOK).Body.String(), tab)
		assert.NotContains(t, MakeRequest(t, NewRequest(t, "GET", "/user2"), http.StatusOK).Body.String(), tab)
		assert.NotContains(t, owner.MakeRequest(t, NewRequest(t, "GET", "/user4"), http.StatusOK).Body.String(), `href="/user4/-/snippets"`)
		// the list page itself keeps its tab
		assert.Contains(t, other.MakeRequest(t, NewRequest(t, "GET", "/user2/-/snippets"), http.StatusOK).Body.String(), tab)
	})

	t.Run("owner and id must match", func(t *testing.T) {
		wrong := "/user4/-/snippets/" + strconv.FormatInt(s.ID, 10)
		for _, path := range []string{"", "/raw/main/run.sh", "/revisions", "/revisions/" + snippetHead(t, s), "/edit"} {
			owner.MakeRequest(t, NewRequest(t, "GET", wrong+path), http.StatusNotFound)
		}
		owner.MakeRequest(t, NewRequestWithValues(t, "POST", wrong+"/delete", map[string]string{"confirm": "on"}), http.StatusNotFound)
		MakeRequest(t, NewRequest(t, "GET", wrong+".git/info/refs?service=git-upload-pack").AddBasicAuth("user2"), http.StatusNotFound)
		unittest.AssertExistsAndLoadBean(t, &snippet_model.Snippet{ID: s.ID})
	})

	t.Run("edit and history", func(t *testing.T) {
		stale := snippetHead(t, s)
		editSnippet(t, owner, link, url.Values{
			"title": {"Deploy helper"}, "visibility": {"internal"}, "message": {"Say bye"},
			"file_name": {"run.sh"}, "file_content": {"echo bye\n"},
		}, http.StatusSeeOther)
		s = snippetByLink(t, link)
		assert.Equal(t, snippet_model.VisibilityInternal, s.Visibility)

		// an edit of the revision before is refused
		body := owner.MakeRequest(t, NewRequestWithURLValues(t, "POST", link+"/edit", url.Values{
			"title": {"Lost"}, "visibility": {"internal"}, "last_commit": {stale},
			"file_name": {"run.sh"}, "file_content": {"echo lost\n"},
		}), http.StatusUnprocessableEntity).Body.String()
		assert.Contains(t, body, "changed meanwhile")
		assert.Equal(t, "Deploy helper", snippetByLink(t, link).Title)

		rev, err := snippet_service.OpenRevision(t.Context(), s, "")
		require.NoError(t, err)
		head := rev.Commit.ID.String()
		files, _, err := rev.Files()
		rev.Close()
		require.NoError(t, err)
		require.Len(t, files, 1)
		assert.Equal(t, "run.sh", files[0].Name)

		body = owner.MakeRequest(t, NewRequest(t, "GET", link+"/revisions"), http.StatusOK).Body.String()
		assert.Contains(t, body, "Say bye")
		assert.Contains(t, body, "Create snippet")

		body = owner.MakeRequest(t, NewRequest(t, "GET", link+"/revisions/"+head), http.StatusOK).Body.String()
		assert.Contains(t, body, "bye")
		assert.Contains(t, body, "notes.md") // removed in this revision
		owner.MakeRequest(t, NewRequest(t, "GET", link+"/revisions/"+strings.Repeat("0", 40)), http.StatusNotFound)
		owner.MakeRequest(t, NewRequest(t, "GET", link+"/revisions/main%20--output=x"), http.StatusNotFound)
		owner.MakeRequest(t, NewRequest(t, "GET", link+"/revisions/"+head[:7]), http.StatusOK)
	})

	t.Run("line ends", func(t *testing.T) {
		crlf := createSnippet(t, owner, 2, "Windows", "private", "a.txt", "one\r\ntwo\r\n", "b.txt", "\nleading newline\n")
		assert.Equal(t, "one\ntwo\n", owner.MakeRequest(t, NewRequest(t, "GET", crlf+"/raw/main/a.txt"), http.StatusOK).Body.String())
		assert.Equal(t, "\nleading newline\n", owner.MakeRequest(t, NewRequest(t, "GET", crlf+"/raw/main/b.txt"), http.StatusOK).Body.String())
		// the form keeps the leading newline: browsers drop one right after <textarea>
		body := owner.MakeRequest(t, NewRequest(t, "GET", crlf+"/edit"), http.StatusOK).Body.String()
		assert.Contains(t, body, "spellcheck=\"false\">\n\nleading newline")
	})

	t.Run("internal is hidden from anonymous users", func(t *testing.T) {
		other.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK)
		assert.Contains(t, other.MakeRequest(t, NewRequest(t, "GET", "/explore/snippets"), http.StatusOK).Body.String(), link)
		assert.Contains(t, other.MakeRequest(t, NewRequest(t, "GET", "/user2/-/snippets"), http.StatusOK).Body.String(), link)
		MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)
		MakeRequest(t, NewRequest(t, "GET", link+"/raw/main/run.sh"), http.StatusNotFound)
		assert.NotContains(t, MakeRequest(t, NewRequest(t, "GET", "/explore/snippets"), http.StatusOK).Body.String(), link)
	})

	t.Run("refused input", func(t *testing.T) {
		values := url.Values{"owner": {"2"}, "title": {"x"}, "visibility": {"private"}, "file_name": {"../x"}, "file_content": {"y"}}
		owner.MakeRequest(t, NewRequestWithURLValues(t, "POST", "/-/snippets/new", values), http.StatusUnprocessableEntity)
		values.Set("file_name", "ok.txt")
		values.Set("owner", "6") // an organization user2 can't create repositories in
		owner.MakeRequest(t, NewRequestWithURLValues(t, "POST", "/-/snippets/new", values), http.StatusUnprocessableEntity)
		values.Set("owner", "2")
		values.Set("visibility", "public")
		defer test.MockVariableValue(&setting.Snippets.AllowPublic, false)()
		owner.MakeRequest(t, NewRequestWithURLValues(t, "POST", "/-/snippets/new", values), http.StatusUnprocessableEntity)
		defer test.MockVariableValue(&setting.Snippets.MaxSize, 4)()
		values.Set("visibility", "private")
		owner.MakeRequest(t, NewRequestWithURLValues(t, "POST", "/-/snippets/new", values), http.StatusSeeOther)
		values.Set("file_content", "too long")
		owner.MakeRequest(t, NewRequestWithURLValues(t, "POST", "/-/snippets/new", values), http.StatusUnprocessableEntity)
	})

	t.Run("organization snippet", func(t *testing.T) {
		orgLink := createSnippet(t, owner, 3, "Team notes", "private", "a.txt", "a\n")
		assert.True(t, strings.HasPrefix(orgLink, "/org3/-/snippets/"), orgLink)
		other.MakeRequest(t, NewRequest(t, "GET", orgLink), http.StatusOK) // user4 is a member
		assert.Contains(t, other.MakeRequest(t, NewRequest(t, "GET", "/org3/-/snippets"), http.StatusOK).Body.String(), orgLink)
		loginUser(t, "user5").MakeRequest(t, NewRequest(t, "GET", orgLink), http.StatusNotFound)
		orgSnippet := snippetByLink(t, orgLink)
		owner.MakeRequest(t, NewRequestWithValues(t, "POST", orgLink+"/delete", map[string]string{"confirm": "on"}), http.StatusSeeOther)
		unittest.AssertNotExistsBean(t, &snippet_model.Snippet{ID: orgSnippet.ID})
		exist, err := util.IsExist(orgSnippet.RepoPath())
		require.NoError(t, err)
		assert.False(t, exist)
	})

	t.Run("archived organization", func(t *testing.T) {
		orgLink := createSnippet(t, owner, 3, "Archived notes", "internal", "a.txt", "a\n")
		require.NoError(t, user_model.UpdateUserCols(t.Context(), &user_model.User{ID: 3, IsArchived: true}, "is_archived"))
		defer func() {
			require.NoError(t, user_model.UpdateUserCols(t.Context(), &user_model.User{ID: 3}, "is_archived"))
		}()
		owner.MakeRequest(t, NewRequest(t, "GET", orgLink), http.StatusOK)
		assert.NotContains(t, owner.MakeRequest(t, NewRequest(t, "GET", "/-/snippets/new"), http.StatusOK).Body.String(), `value="3"`)
		owner.MakeRequest(t, NewRequestWithURLValues(t, "POST", "/-/snippets/new", url.Values{
			"owner": {"3"}, "title": {"x"}, "visibility": {"private"}, "file_name": {"a"}, "file_content": {"a"},
		}), http.StatusUnprocessableEntity)
		owner.MakeRequest(t, NewRequest(t, "GET", orgLink+"/edit"), http.StatusNotFound)
	})

	t.Run("maintenance read-only", func(t *testing.T) {
		defer setMaintenance(t, setting.MaintenanceReadOnly, time.Time{})()
		owner.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK)
		editSnippet(t, owner, link, url.Values{
			"title": {"In maintenance"}, "visibility": {"internal"}, "file_name": {"run.sh"}, "file_content": {"x"},
		}, http.StatusSeeOther)
		assertMaintenanceFlash(t, owner)
		assert.Equal(t, "Deploy helper", snippetByLink(t, link).Title)
	})

	t.Run("disabled", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Snippets.Enabled, false)()
		owner.MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)
		owner.MakeRequest(t, NewRequest(t, "GET", "/-/snippets/new"), http.StatusNotFound)
	})
}

func TestSnippetGit(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		owner := loginUser(t, "user2")
		link := createSnippet(t, owner, 2, "Git snippet", "internal", "a.txt", "first\n")
		s := snippetByLink(t, link)
		gitURL := func(user string) string {
			return snippetGitURL(u, link, user, userPassword).String()
		}
		// clone clones the snippet as user (password password) and keeps the credentials for pushes
		clone := func(t *testing.T, user, password string) string {
			dir := t.TempDir()
			v := snippetGitURL(u, link, user, password)
			require.NoError(t, git.Clone(t.Context(), v.String(), dir, git.CloneRepoOptions{}))
			doGitSetRemoteURL(dir, "origin", v)(t)
			return dir
		}

		t.Run("anonymous clone of an internal snippet asks for credentials", func(t *testing.T) {
			require.Error(t, git.Clone(t.Context(), gitURL(""), t.TempDir(), git.CloneRepoOptions{}))
		})

		t.Run("another user clones but can't push", func(t *testing.T) {
			dir := clone(t, "user4", userPassword)
			content, err := os.ReadFile(filepath.Join(dir, "a.txt"))
			require.NoError(t, err)
			assert.Equal(t, "first\n", string(content))
			commitSnippetFile(t, dir, "b.txt", "by user4\n")
			assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", "main"), "403")
		})

		t.Run("a read-only token can't push", func(t *testing.T) {
			token := getTokenForLoggedInUser(t, owner, auth_model.AccessTokenScopeReadRepository)
			dir := clone(t, "user2", token)
			commitSnippetFile(t, dir, "b.txt", "by token\n")
			assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", "main"), "403")
		})

		t.Run("the owner pushes", func(t *testing.T) {
			dir := clone(t, "user2", userPassword)
			commitSnippetFile(t, dir, "b.txt", "pushed\n")
			doGitPushTestRepository(dir, "origin", "main")(t)
			resp := owner.MakeRequest(t, NewRequest(t, "GET", link+"/raw/main/b.txt"), http.StatusOK)
			assert.Equal(t, "pushed\n", resp.Body.String())
			// deleting the branch is refused
			assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", ":main"), "can't be deleted")
		})

		t.Run("only the branch main", func(t *testing.T) {
			dir := clone(t, "user2", userPassword)
			commitSnippetFile(t, dir, "c.txt", "other branch\n")
			assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", "HEAD:refs/heads/other"), "only ref you can push")
			_, _, err := git.NewCommand(t.Context(), "tag", "v1").RunStdString(&git.RunOpts{Dir: dir})
			require.NoError(t, err)
			assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", "v1"), "only ref you can push")
			assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", "HEAD:refs/for/main"), "only ref you can push")
		})

		t.Run("limited tokens", func(t *testing.T) {
			publicOnly := getTokenForLoggedInUser(t, owner, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopePublicOnly)
			require.Error(t, git.Clone(t.Context(), snippetGitURL(u, link, "user2", publicOnly).String(), t.TempDir(), git.CloneRepoOptions{}))
			repoLimited := createFineGrainedRepoAccessToken(t, "user2", []auth_model.AccessTokenScope{auth_model.AccessTokenScopeWriteRepository}, []int64{1})
			require.Error(t, git.Clone(t.Context(), snippetGitURL(u, link, "user2", repoLimited).String(), t.TempDir(), git.CloneRepoOptions{}))
		})

		t.Run("reads and pushes are recorded", func(t *testing.T) {
			audit_model.ResetActivity()
			since := auditSinceID(t)
			dir := clone(t, "user2", userPassword)
			commitSnippetFile(t, dir, "d.txt", "recorded\n")
			doGitPushTestRepository(dir, "origin", "main")(t)
			var actions []string
			require.NoError(t, db.GetEngine(t.Context()).Table("audit_event").Cols("action").
				Where("id > ? AND target_type = ? AND target_id = ?", since, "snippet", s.ID).OrderBy("id").Find(&actions))
			// a clone with protocol v2 reads twice (refs, then objects)
			require.NotEmpty(t, actions)
			assert.Equal(t, "activity.git.read", actions[0])
			assert.Equal(t, "activity.git.push", actions[len(actions)-1])
		})

		t.Run("web edits keep what git pushed", func(t *testing.T) {
			dir := clone(t, "user2", userPassword)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "tool.sh"), []byte("#!/bin/sh\n"), 0o755))
			require.NoError(t, os.Symlink("a.txt", filepath.Join(dir, "link")))
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "sub"), 0o755))
			commitSnippetFile(t, dir, "sub/inner.txt", "inner\n")
			doGitPushTestRepository(dir, "origin", "main")(t)

			values := url.Values{"title": {"Git snippet"}, "visibility": {"internal"}}
			for _, name := range []string{"a.txt", "b.txt", "d.txt", "tool.sh"} {
				values.Add("file_name", name)
				values.Add("file_content", "edited "+name+"\n")
			}
			editSnippet(t, owner, link, values, http.StatusSeeOther)
			tree, _, err := git.NewCommand(t.Context(), "ls-tree", "main").RunStdString(&git.RunOpts{Dir: s.RepoPath()})
			require.NoError(t, err)
			assert.Regexp(t, `100755 blob \w+\ttool.sh`, tree)
			assert.Regexp(t, `120000 blob \w+\tlink`, tree)
			assert.Regexp(t, `040000 tree \w+\tsub`, tree)

			// a file that isn't text is changed only with git
			_, _, err = git.NewCommand(t.Context(), "pull", "origin", "main").RunStdString(&git.RunOpts{Dir: dir})
			require.NoError(t, err)
			commitSnippetFile(t, dir, "image.bin", "\x00\x01\x02")
			doGitPushTestRepository(dir, "origin", "main")(t)
			owner.MakeRequest(t, NewRequest(t, "GET", link+"/edit"), http.StatusSeeOther)
			body := editSnippet(t, owner, link, url.Values{
				"title": {"Git snippet"}, "visibility": {"internal"}, "file_name": {"a.txt"}, "file_content": {"x"},
			}, http.StatusUnprocessableEntity).Body.String()
			assert.Contains(t, body, "can&#39;t be edited here")
			assert.Contains(t, owner.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK).Body.String(), "This file is not text.")

			// a page shows at most MAX_FILES files
			defer test.MockVariableValue(&setting.Snippets.MaxFiles, 2)()
			assert.Contains(t, owner.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK).Body.String(), "more files are not shown")
		})

		t.Run("maintenance read-only", func(t *testing.T) {
			defer setMaintenance(t, setting.MaintenanceReadOnly, time.Time{})()
			dir := clone(t, "user2", userPassword)
			commitSnippetFile(t, dir, "e.txt", "in maintenance\n")
			assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", "main"), "503")
		})

		t.Run("a push larger than the limit is refused", func(t *testing.T) {
			defer test.MockVariableValue(&setting.Snippets.MaxSize, 100)()
			dir := clone(t, "user2", userPassword)
			commitSnippetFile(t, dir, "big.txt", strings.Repeat("random-ish content "+time.Now().String(), 200))
			assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", "main"), "maximum allowed size")
		})

		t.Run("revision limits", func(t *testing.T) {
			fresh := createSnippet(t, owner, 2, "Limits", "private", "a.txt", "a\n")
			v := snippetGitURL(u, fresh, "user2", userPassword)
			push := func(t *testing.T, files int, content string) string {
				dir := t.TempDir()
				require.NoError(t, git.Clone(t.Context(), v.String(), dir, git.CloneRepoOptions{}))
				doGitSetRemoteURL(dir, "origin", v)(t)
				for i := range files {
					require.NoError(t, os.WriteFile(filepath.Join(dir, "f"+strconv.Itoa(i)), []byte(content), 0o644))
				}
				commitSnippetFile(t, dir, "a.txt", "changed\n")
				return doGitPushTestRepositoryFail(t, dir, "origin", "main")
			}
			t.Run("files", func(t *testing.T) {
				defer test.MockVariableValue(&setting.Snippets.MaxFiles, 3)()
				assert.Contains(t, push(t, 3, "x"), "at most 3 files")
			})
			t.Run("bytes of a revision", func(t *testing.T) {
				// one compressed blob in many files: a small pack, a large revision
				defer test.MockVariableValue(&setting.Snippets.MaxSize, 4000)()
				assert.Contains(t, push(t, 10, strings.Repeat("a", 1000)), "at most 4000 bytes together")
			})
		})

		t.Run("every new commit is checked", func(t *testing.T) {
			defer test.MockVariableValue(&setting.Snippets.MaxSize, 4000)()
			fresh := createSnippet(t, owner, 2, "Every commit", "private", "a.txt", "a\n")
			v := snippetGitURL(u, fresh, "user2", userPassword)
			clone := func(t *testing.T) string {
				dir := t.TempDir()
				require.NoError(t, git.Clone(t.Context(), v.String(), dir, git.CloneRepoOptions{}))
				doGitSetRemoteURL(dir, "origin", v)(t)
				return dir
			}
			t.Run("an earlier commit above the limits", func(t *testing.T) {
				dir := clone(t)
				commitSnippetFile(t, dir, "big.txt", strings.Repeat("a", 5000))
				require.NoError(t, os.Remove(filepath.Join(dir, "big.txt")))
				commitSnippetFile(t, dir, "a.txt", "small again\n")
				assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", "main"), "at most 4000 bytes together")
			})
			t.Run("the new objects together above the limit", func(t *testing.T) {
				dir := clone(t)
				for i := range 5 {
					commitSnippetFile(t, dir, "a.txt", strings.Repeat(strconv.Itoa(i), 1000))
				}
				assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", "main"), "may bring at most 4000 bytes")
			})
		})

		t.Run("a rewritten history frees its space", func(t *testing.T) {
			// the repository may take 80000 bytes on disk, the branch 40000
			defer test.MockVariableValue(&setting.Snippets.MaxSize, 40000)()
			fresh := createSnippet(t, owner, 2, "Rewritten", "private", "a.txt", "a\n")
			v := snippetGitURL(u, fresh, "user2", userPassword)
			dir := t.TempDir()
			require.NoError(t, git.Clone(t.Context(), v.String(), dir, git.CloneRepoOptions{}))
			doGitSetRemoteURL(dir, "origin", v)(t)
			random := func() string {
				b := make([]byte, 30000) // doesn't compress
				_, err := rand.Read(b)
				require.NoError(t, err)
				return string(b)
			}
			commitSnippetFile(t, dir, "big.txt", random())
			doGitPushTestRepository(dir, "origin", "main")(t)
			// each push needs room for the old and the new file until the server prunes the old one
			for range 3 {
				_, _, err := git.NewCommand(t.Context(), "reset", "--hard", "HEAD~1").RunStdString(&git.RunOpts{Dir: dir})
				require.NoError(t, err)
				commitSnippetFile(t, dir, "big.txt", random())
				doGitPushTestRepository(dir, "origin", "+main")(t)
			}
			resp := owner.MakeRequest(t, NewRequest(t, "GET", fresh+"/raw/main/big.txt"), http.StatusOK)
			assert.Len(t, resp.Body.String(), 30000)
		})

		t.Run("snippet limits on a repository push refuse it", func(t *testing.T) {
			t.Setenv(private.EnvSnippetLimits, "1:1")
			r := *u
			r.Path, r.User = "/user2/repo1.git", url.UserPassword("user2", userPassword)
			dir := t.TempDir()
			require.NoError(t, git.Clone(t.Context(), r.String(), dir, git.CloneRepoOptions{}))
			doGitSetRemoteURL(dir, "origin", &r)(t)
			commitSnippetFile(t, dir, "env.txt", "not a snippet\n")
			// the limits never switch checks off: what isn't a snippet's repository is refused, not pushed unchecked
			assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", "HEAD:refs/heads/snippet-env"), "not a snippet's repository")
		})

		t.Run("a private snippet is not found for others", func(t *testing.T) {
			s.Visibility = snippet_model.VisibilityPrivate
			require.NoError(t, snippet_model.Update(t.Context(), s))
			require.Error(t, git.Clone(t.Context(), gitURL("user4"), t.TempDir(), git.CloneRepoOptions{}))
		})
	})
}

func snippetGitURL(u *url.URL, link, user, password string) *url.URL {
	v := *u
	v.Path = link + ".git"
	if user != "" {
		v.User = url.UserPassword(user, password)
	}
	return &v
}

func commitSnippetFile(t *testing.T, dir, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	require.NoError(t, git.AddChanges(dir, true))
	sig := &git.Signature{Name: "test", Email: "test@example.com", When: time.Now()}
	require.NoError(t, git.CommitChanges(dir, git.CommitChangesOptions{Committer: sig, Author: sig, Message: "add " + name}))
}

func TestSnippetTrashedOwner(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	u := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 8})
	s := &snippet_model.Snippet{Title: "trashed", Visibility: snippet_model.VisibilityPublic}
	require.NoError(t, snippet_service.Create(t.Context(), u, u, s, []snippet_service.File{{Name: "a.txt", Content: "a"}}))
	MakeRequest(t, NewRequest(t, "GET", s.Link()), http.StatusOK)
	_, err := db.GetEngine(t.Context()).Exec("UPDATE `user` SET trashed_unix = ? WHERE id = ?", timeutil.TimeStampNow(), u.ID)
	require.NoError(t, err)
	MakeRequest(t, NewRequest(t, "GET", s.Link()), http.StatusNotFound)
	MakeRequest(t, NewRequest(t, "GET", s.Link()+"/raw/main/a.txt"), http.StatusNotFound)
	assert.NotContains(t, MakeRequest(t, NewRequest(t, "GET", "/explore/snippets"), http.StatusOK).Body.String(), s.Link())
}

func TestSnippetOrgDelete(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	org := &organization.Organization{Name: "snippet-org", Visibility: structs.VisibleTypePublic}
	require.NoError(t, organization.CreateOrganization(t.Context(), org, owner))
	s := &snippet_model.Snippet{Title: "team"}
	require.NoError(t, snippet_service.Create(t.Context(), owner, org.AsUser(), s, []snippet_service.File{{Name: "a.txt", Content: "a"}}))
	require.NoError(t, org_service.DeleteOrganization(t.Context(), org, false))
	unittest.AssertNotExistsBean(t, &snippet_model.Snippet{ID: s.ID})
	exist, err := util.IsExist(snippet_model.OwnerPath(org.ID))
	require.NoError(t, err)
	assert.False(t, exist)
}

func TestSnippetUserDelete(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	u := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 8})
	s := &snippet_model.Snippet{Title: "mine"}
	require.NoError(t, snippet_service.Create(t.Context(), u, u, s, []snippet_service.File{{Name: "a.txt", Content: "a"}}))
	exist, err := util.IsExist(s.RepoPath())
	require.NoError(t, err)
	require.True(t, exist)
	since := auditSinceID(t)

	require.NoError(t, user_service.DeleteUser(t.Context(), u, false))

	unittest.AssertNotExistsBean(t, &snippet_model.Snippet{ID: s.ID})
	exist, err = util.IsExist(snippet_model.OwnerPath(u.ID))
	require.NoError(t, err)
	assert.False(t, exist)
	var found bool
	for _, e := range auditSince(t, since) {
		if e.Action == "account.snippet.deleted" && e.TargetID == s.ID {
			found = true
		}
	}
	assert.True(t, found)
}
