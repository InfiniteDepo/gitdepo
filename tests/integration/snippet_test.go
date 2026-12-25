// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	snippet_model "forgejo.org/models/snippet"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/util"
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
		MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)
		assert.NotContains(t, other.MakeRequest(t, NewRequest(t, "GET", "/explore/snippets"), http.StatusOK).Body.String(), link)
		other.MakeRequest(t, NewRequestWithValues(t, "POST", link+"/edit", map[string]string{"title": "x"}), http.StatusNotFound)
	})

	t.Run("edit and history", func(t *testing.T) {
		owner.MakeRequest(t, NewRequestWithURLValues(t, "POST", link+"/edit", url.Values{
			"title": {"Deploy helper"}, "visibility": {"internal"}, "message": {"Say bye"},
			"file_name": {"run.sh"}, "file_content": {"echo bye\n"},
		}), http.StatusSeeOther)
		s = snippetByLink(t, link)
		assert.Equal(t, snippet_model.VisibilityInternal, s.Visibility)

		rev, err := snippet_service.OpenRevision(t.Context(), s, "")
		require.NoError(t, err)
		head := rev.Commit.ID.String()
		files, err := rev.Files()
		rev.Close()
		require.NoError(t, err)
		require.Len(t, files, 1)
		assert.Equal(t, "run.sh", files[0].Name)

		body := owner.MakeRequest(t, NewRequest(t, "GET", link+"/revisions"), http.StatusOK).Body.String()
		assert.Contains(t, body, "Say bye")
		assert.Contains(t, body, "Create snippet")

		body = owner.MakeRequest(t, NewRequest(t, "GET", link+"/revisions/"+head), http.StatusOK).Body.String()
		assert.Contains(t, body, "bye")
		assert.Contains(t, body, "notes.md") // removed in this revision
		owner.MakeRequest(t, NewRequest(t, "GET", link+"/revisions/"+strings.Repeat("0", 40)), http.StatusNotFound)
		owner.MakeRequest(t, NewRequest(t, "GET", link+"/revisions/main%20--output=x"), http.StatusNotFound)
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
			assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", ":main"), "deletion prohibited")
		})

		t.Run("a push larger than the limit is refused", func(t *testing.T) {
			defer test.MockVariableValue(&setting.Snippets.MaxSize, 100)()
			dir := clone(t, "user2", userPassword)
			commitSnippetFile(t, dir, "big.txt", strings.Repeat("random-ish content "+time.Now().String(), 200))
			assert.Contains(t, doGitPushTestRepositoryFail(t, dir, "origin", "main"), "maximum allowed size")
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
