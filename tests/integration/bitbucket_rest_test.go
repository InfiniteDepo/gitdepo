// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	repo_service "forgejo.org/services/repository"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bitbucketShape checks that got has the shape of the recorded Bitbucket 10.2 example: the same keys with the same
// JSON types, every element of a list like the example's first one. Keys in optional may be missing.
func bitbucketShape(t *testing.T, path string, want, got any, optional ...string) {
	t.Helper()
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !assert.True(t, ok, "%s: want an object, got %v", path, got) {
			return
		}
		for k := range g {
			assert.Contains(t, w, k, "%s: key %q is not in Bitbucket's shape", path, k)
		}
		for k, wv := range w {
			gv, ok := g[k]
			if !ok {
				assert.Contains(t, optional, k, "%s: key %q is missing", path, k)
				continue
			}
			bitbucketShape(t, path+"."+k, wv, gv, optional...)
		}
	case []any:
		g, ok := got.([]any)
		if !assert.True(t, ok, "%s: want a list, got %v", path, got) || len(w) == 0 {
			return
		}
		for i, gv := range g {
			bitbucketShape(t, fmt.Sprintf("%s[%d]", path, i), w[0], gv, optional...)
		}
	default:
		assert.IsType(t, want, got, "%s", path)
	}
}

func bitbucketExample(t *testing.T, name string) any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(filepath.Dir(setting.AppPath), "tests", "integration", "schemas", "bitbucket-10.2", name+".json"))
	require.NoError(t, err)
	var v any
	require.NoError(t, json.Unmarshal(data, &v))
	return v
}

// TestBitbucketREST reads org3's projects through the Bitbucket REST API subset. org3 is public and owned by user2;
// user5 is no member. PLAT (imported, key PLAT) holds the private repo3 and the public, empty site; "hidden" has
// no Bitbucket key (ORG3~HIDDEN) and holds only the private repo5.
func TestBitbucketREST(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	ctx := audit_model.WithSystem(t.Context(), "test")
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	plat, err := repo_model.CreateRepoGroup(ctx, org3, "platform", "The platform team")
	require.NoError(t, err)
	hidden, err := repo_model.CreateRepoGroup(ctx, org3, "hidden", "")
	require.NoError(t, err)
	require.NoError(t, db.Insert(ctx, &repo_model.BitbucketOrigin{OwnerID: 3, GroupID: plat.ID, ProjectKey: "PLAT", Server: "https://bitbucket.example.org"}))
	require.NoError(t, db.Insert(ctx, &repo_model.BitbucketOrigin{RepoID: 3, ProjectKey: "OLD", Slug: "legacy-api", Server: "https://bitbucket.example.org"}))
	for repoID, groupID := range map[int64]int64{3: plat.ID, 5: hidden.ID} {
		// repo3 has a pending transfer in the fixtures, which refuses a move
		_, err := db.Exec(ctx, "DELETE FROM repo_transfer WHERE repo_id = ?", repoID)
		require.NoError(t, err)
		_, err = db.Exec(ctx, "UPDATE repository SET status = ? WHERE id = ?", repo_model.RepositoryReady, repoID)
		require.NoError(t, err)
		require.NoError(t, repo_service.MoveRepository(ctx, admin, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repoID}), groupID))
	}
	user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	_, err = repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{Name: "site", GroupID: plat.ID})
	require.NoError(t, err)
	// repo5 was imported as PLAT/web, then renamed and moved; a new public repository took the name "web" in PLAT
	require.NoError(t, db.Insert(ctx, &repo_model.BitbucketOrigin{RepoID: 5, ProjectKey: "PLAT", Slug: "web", Server: "https://bitbucket.example.org"}))
	_, err = repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{Name: "web", GroupID: plat.ID})
	require.NoError(t, err)

	repo3 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
	// two commits on a new branch "feature", made the default branch (a push to master would re-check fixture PRs)
	for i, name := range []string{"a.txt", "b.txt"} {
		opts := &files_service.ChangeRepoFilesOptions{
			Files:     []*files_service.ChangeRepoFile{{Operation: "create", TreePath: name, ContentReader: strings.NewReader(name)}},
			OldBranch: []string{"master", "feature"}[i],
			NewBranch: "feature",
		}
		_, err = files_service.ChangeRepoFiles(ctx, repo3, admin, opts)
		require.NoError(t, err)
	}
	_, err = db.Exec(ctx, "UPDATE repository SET default_branch = 'feature' WHERE id = 3")
	require.NoError(t, err)
	gitRepo, err := gitrepo.OpenRepository(ctx, repo3)
	require.NoError(t, err)
	defer gitRepo.Close()
	require.NoError(t, gitRepo.CreateTag("v1.0", "feature"))
	require.NoError(t, gitRepo.CreateAnnotatedTag("release/v2.0", "the second release", "feature~1"))
	head, err := gitRepo.GetBranchCommit("feature")
	require.NoError(t, err)

	readScopes := []auth_model.AccessTokenScope{auth_model.AccessTokenScopeReadOrganization, auth_model.AccessTokenScopeReadRepository}
	owner := getUserToken(t, "user2", readScopes...)
	other := getUserToken(t, "user5", readScopes...)

	get := func(t *testing.T, token, path string, status int) map[string]any {
		t.Helper()
		req := NewRequest(t, "GET", path)
		if token != "" {
			req.AddTokenAuth(token)
		}
		resp := MakeRequest(t, req, status)
		if status == http.StatusNoContent {
			return nil
		}
		assert.True(t, strings.HasPrefix(resp.Header().Get("Content-Type"), "application/json"), resp.Header().Get("Content-Type"))
		var v map[string]any
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &v), resp.Body.String())
		return v
	}
	// page checks the paging fields and the shape of every value; it returns the values
	page := func(t *testing.T, v map[string]any, element string, optional ...string) []map[string]any {
		t.Helper()
		bitbucketShape(t, "page", bitbucketExample(t, "page"), v, "nextPageStart")
		values := []map[string]any{}
		for _, e := range v["values"].([]any) {
			bitbucketShape(t, element, bitbucketExample(t, element), e, optional...)
			values = append(values, e.(map[string]any))
		}
		assert.EqualValues(t, len(values), v["size"])
		return values
	}
	field := func(values []map[string]any, key string) []any {
		out := []any{}
		for _, v := range values {
			out = append(out, v[key])
		}
		return out
	}
	errorOf := func(t *testing.T, v map[string]any) (message, exception string) {
		t.Helper()
		bitbucketShape(t, "error", bitbucketExample(t, "error"), v)
		e := v["errors"].([]any)[0].(map[string]any)
		return e["message"].(string), e["exceptionName"].(string)
	}

	t.Run("application properties", func(t *testing.T) {
		for _, version := range []string{"1.0", "latest"} {
			v := get(t, "", "/rest/api/"+version+"/application-properties", http.StatusOK)
			bitbucketShape(t, "properties", bitbucketExample(t, "application-properties"), v)
			assert.Equal(t, "10.2.11", v["version"])
			assert.Equal(t, "gitdepo", v["displayName"])
		}
	})

	t.Run("projects", func(t *testing.T) {
		keys := func(token string) []any {
			return field(page(t, get(t, token, "/rest/api/1.0/projects", http.StatusOK), "project", "description"), "key")
		}
		assert.Equal(t, []any{"ORG3~HIDDEN", "PLAT"}, keys(owner))
		// a project holding a repository the caller can see is visible, one holding only hidden ones is not
		assert.Equal(t, []any{"PLAT"}, keys(other))
		assert.Equal(t, []any{"PLAT"}, keys(""))

		v := get(t, owner, "/rest/api/latest/projects?limit=1", http.StatusOK)
		page(t, v, "project", "description")
		assert.Equal(t, false, v["isLastPage"])
		assert.EqualValues(t, 1, v["nextPageStart"])
		v = get(t, owner, "/rest/api/latest/projects?limit=1&start=1", http.StatusOK)
		assert.Equal(t, []any{"PLAT"}, field(page(t, v, "project", "description"), "key"))
		assert.Equal(t, true, v["isLastPage"])
		assert.NotContains(t, v, "nextPageStart")
		assert.EqualValues(t, 1000, get(t, owner, "/rest/api/1.0/projects?limit=5000", http.StatusOK)["limit"])
		assert.Equal(t, []any{"PLAT"}, field(page(t, get(t, owner, "/rest/api/1.0/projects?name=plat", http.StatusOK), "project"), "key"))

		for _, key := range []string{"PLAT", "plat"} {
			v := get(t, other, "/rest/api/1.0/projects/"+key, http.StatusOK)
			bitbucketShape(t, "project", bitbucketExample(t, "project"), v)
			assert.Equal(t, "PLAT", v["key"])
			assert.EqualValues(t, plat.ID, v["id"])
			assert.Equal(t, "platform", v["name"])
			assert.Equal(t, "The platform team", v["description"])
			assert.Equal(t, setting.AppURL+"org3/platform", v["links"].(map[string]any)["self"].([]any)[0].(map[string]any)["href"])
		}
		assert.Equal(t, "ORG3~HIDDEN", get(t, owner, "/rest/api/1.0/projects/org3~hidden", http.StatusOK)["key"])

		// a project the caller can't see answers exactly like a missing one
		hiddenBody := get(t, other, "/rest/api/1.0/projects/ORG3~HIDDEN", http.StatusNotFound)
		missingBody := get(t, other, "/rest/api/1.0/projects/ORG3~NONE", http.StatusNotFound)
		message, exception := errorOf(t, hiddenBody)
		assert.Equal(t, "Project ORG3~HIDDEN does not exist.", message)
		assert.Equal(t, "com.atlassian.bitbucket.project.NoSuchProjectException", exception)
		missing, _ := errorOf(t, missingBody)
		assert.Equal(t, message, strings.ReplaceAll(missing, "NONE", "HIDDEN"))
		assert.Equal(t, hiddenBody, get(t, "", "/rest/api/1.0/projects/ORG3~HIDDEN", http.StatusNotFound))
		get(t, owner, "/rest/api/1.0/projects/NOPE", http.StatusNotFound)
	})

	t.Run("repositories", func(t *testing.T) {
		slugs := func(token, key string) []any {
			return field(page(t, get(t, token, "/rest/api/1.0/projects/"+key+"/repos", http.StatusOK), "repository", "description"), "slug")
		}
		assert.Equal(t, []any{"repo3", "site", "web"}, slugs(owner, "PLAT"))
		assert.Equal(t, []any{"site", "web"}, slugs(other, "PLAT"))
		assert.Equal(t, []any{"repo5"}, slugs(owner, "ORG3~HIDDEN"))
		get(t, other, "/rest/api/1.0/projects/ORG3~HIDDEN/repos", http.StatusNotFound)

		for _, path := range []string{"PLAT/repos/repo3", "plat/repos/REPO3", "OLD/repos/legacy-api"} {
			v := get(t, owner, "/rest/api/1.0/projects/"+path, http.StatusOK)
			bitbucketShape(t, "repository", bitbucketExample(t, "repository"), v, "description")
			assert.Equal(t, "repo3", v["slug"])
			assert.EqualValues(t, 3, v["id"])
			assert.Equal(t, false, v["public"])
			assert.Equal(t, "PLAT", v["project"].(map[string]any)["key"])
			links := v["links"].(map[string]any)
			assert.Equal(t, setting.AppURL+"org3/platform/repo3", links["self"].([]any)[0].(map[string]any)["href"])
			assert.Contains(t, field(toMaps(links["clone"]), "href"), setting.AppURL+"org3/platform/repo3.git")
		}
		v := get(t, other, "/rest/api/1.0/projects/PLAT/repos/site", http.StatusOK)
		assert.Equal(t, true, v["public"])

		// a repository the caller can't see answers exactly like a missing one
		hiddenBody := get(t, other, "/rest/api/1.0/projects/PLAT/repos/repo3", http.StatusNotFound)
		message, exception := errorOf(t, hiddenBody)
		assert.Equal(t, "Repository PLAT/repo3 does not exist.", message)
		assert.Equal(t, "com.atlassian.bitbucket.repository.NoSuchRepositoryException", exception)
		assert.Equal(t, hiddenBody, get(t, "", "/rest/api/1.0/projects/PLAT/repos/repo3", http.StatusNotFound))
		assert.Equal(t, hiddenBody, get(t, other, "/rest/api/1.0/projects/PLAT/repos/repo3/branches", http.StatusNotFound))
		for _, path := range []string{"PLAT/repos/none", "NOPE/repos/repo3", "ORG3~HIDDEN/repos/repo3"} {
			missing, _ := errorOf(t, get(t, owner, "/rest/api/1.0/projects/"+path, http.StatusNotFound))
			assert.Equal(t, "Repository "+strings.Replace(path, "/repos/", "/", 1)+" does not exist.", missing)
		}
		get(t, other, "/rest/api/1.0/projects/ORG3~HIDDEN/repos/repo5", http.StatusNotFound)
		get(t, owner, "/rest/api/1.0/projects/ORG3~HIDDEN/repos/repo5", http.StatusOK)
	})

	t.Run("an imported path wins over a name, as for /scm", func(t *testing.T) {
		scm, err := repo_model.GetRepositoryByBitbucketPath(ctx, "PLAT", "web")
		require.NoError(t, err)
		assert.EqualValues(t, 5, scm.ID)
		v := get(t, owner, "/rest/api/1.0/projects/PLAT/repos/web", http.StatusOK)
		assert.EqualValues(t, 5, v["id"])
		assert.Equal(t, "repo5", v["slug"])
		assert.Equal(t, "ORG3~HIDDEN", v["project"].(map[string]any)["key"])
		// someone who can't see repo5 gets the 404, never the public repository named "web"
		message, _ := errorOf(t, get(t, other, "/rest/api/1.0/projects/PLAT/repos/web", http.StatusNotFound))
		assert.Equal(t, "Repository PLAT/web does not exist.", message)
		MakeRequest(t, NewRequest(t, "GET", "/scm/PLAT/web.git/info/refs?service=git-upload-pack").AddTokenAuth(owner), http.StatusOK)
		// the new "web" is reached by the project's ORG~PROJECT key, which no import holds
		v = get(t, other, "/rest/api/1.0/projects/ORG3~PLATFORM/repos/web", http.StatusOK)
		assert.Equal(t, "web", v["slug"])
		assert.NotEqualValues(t, 5, v["id"])
	})

	t.Run("branches", func(t *testing.T) {
		base := "/rest/api/1.0/projects/PLAT/repos/repo3"
		values := page(t, get(t, owner, base+"/branches", http.StatusOK), "branch")
		assert.Equal(t, []any{"feature", "master", "test_branch"}, field(values, "displayId"))
		assert.Equal(t, []any{true, false, false}, field(values, "isDefault"))
		assert.Equal(t, head.ID.String(), values[0]["latestCommit"])
		assert.Equal(t, "refs/heads/feature", values[0]["id"])
		assert.Equal(t, []any{"test_branch"}, field(page(t, get(t, owner, base+"/branches?filterText=test", http.StatusOK), "branch"), "displayId"))
		assert.Equal(t, "feature", page(t, get(t, owner, base+"/branches?orderBy=MODIFICATION", http.StatusOK), "branch")[0]["displayId"])
		v := get(t, owner, base+"/branches?limit=1&start=1", http.StatusOK)
		assert.Equal(t, []any{"master"}, field(page(t, v, "branch"), "displayId"))
		assert.EqualValues(t, 2, v["nextPageStart"])

		v = get(t, owner, base+"/branches/default", http.StatusOK)
		bitbucketShape(t, "branch", bitbucketExample(t, "branch"), v)
		assert.Equal(t, "feature", v["displayId"])
		v = get(t, owner, base+"/default-branch", http.StatusOK)
		bitbucketShape(t, "default-branch", bitbucketExample(t, "minimal-ref"), v)
		assert.Equal(t, "refs/heads/feature", v["id"])

		// the empty repository
		empty := "/rest/api/1.0/projects/PLAT/repos/site"
		assert.Empty(t, page(t, get(t, other, empty+"/branches", http.StatusOK), "branch"))
		get(t, other, empty+"/branches/default", http.StatusNoContent)
		assert.Empty(t, page(t, get(t, other, empty+"/commits", http.StatusOK), "commit"))
	})

	t.Run("tags", func(t *testing.T) {
		base := "/rest/api/1.0/projects/PLAT/repos/repo3"
		values := page(t, get(t, owner, base+"/tags", http.StatusOK), "tag", "hash")
		assert.Equal(t, []any{"release/v2.0", "v1.0"}, field(values, "displayId"))
		assert.Equal(t, head.Parents[0].String(), values[0]["latestCommit"])
		assert.NotEqual(t, values[0]["latestCommit"], values[0]["hash"], "an annotated tag has its own object")
		assert.Equal(t, head.ID.String(), values[1]["latestCommit"])
		assert.NotContains(t, values[1], "hash", "a lightweight tag has no tag object")
		assert.Equal(t, []any{"v1.0"}, field(page(t, get(t, owner, base+"/tags?filterText=V1", http.StatusOK), "tag", "hash"), "displayId"))

		v := get(t, owner, base+"/tags/release/v2.0", http.StatusOK)
		bitbucketShape(t, "tag", bitbucketExample(t, "tag"), v)
		assert.Equal(t, "refs/tags/release/v2.0", v["id"])
		_, exception := errorOf(t, get(t, owner, base+"/tags/release", http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.repository.NoSuchTagException", exception)
	})

	t.Run("commits", func(t *testing.T) {
		base := "/rest/api/1.0/projects/PLAT/repos/repo3"
		v := get(t, owner, base+"/commits?limit=2", http.StatusOK)
		values := page(t, v, "commit")
		require.Len(t, values, 2)
		assert.Equal(t, head.ID.String(), values[0]["id"])
		assert.Equal(t, head.ID.String()[:11], values[0]["displayId"])
		assert.Equal(t, false, v["isLastPage"])
		assert.EqualValues(t, 2, v["nextPageStart"])
		v = get(t, owner, base+"/commits?limit=2&start=2", http.StatusOK)
		last := page(t, v, "commit")
		require.Len(t, last, 1)
		assert.Equal(t, "2a47ca4b614a9f5a43abbd5ad851a54a616ffee6", last[0]["id"])
		assert.Equal(t, true, v["isLastPage"])

		assert.Len(t, page(t, get(t, owner, base+"/commits?since=2a47ca4b614a9f5a43abbd5ad851a54a616ffee6", http.StatusOK), "commit"), 2)
		assert.Equal(t, []any{values[1]["id"]}, field(page(t, get(t, owner, base+"/commits?path=a.txt", http.StatusOK), "commit"), "id"))
		assert.Equal(t, []any{"d22b4d4daa5be07329fcef6ed458f00cf3392da0", "2a47ca4b614a9f5a43abbd5ad851a54a616ffee6"},
			field(page(t, get(t, owner, base+"/commits?until=test_branch", http.StatusOK), "commit"), "id"))

		c := get(t, owner, base+"/commits/"+head.ID.String(), http.StatusOK)
		bitbucketShape(t, "commit", bitbucketExample(t, "commit"), c)
		assert.Equal(t, values[1]["id"], c["parents"].([]any)[0].(map[string]any)["id"])
		assert.EqualValues(t, head.Author.When.UnixMilli(), c["authorTimestamp"])

		for _, path := range []string{"/commits/" + strings.Repeat("0", 40), "/commits?until=nope", "/commits?since=nope"} {
			_, exception := errorOf(t, get(t, owner, base+path, http.StatusNotFound))
			assert.Equal(t, "com.atlassian.bitbucket.commit.NoSuchCommitException", exception, path)
		}
	})

	t.Run("authentication", func(t *testing.T) {
		path := "/rest/api/1.0/projects/PLAT/repos/repo3"
		// Basic with a token as the password, as Bitbucket clients send it
		req := NewRequest(t, "GET", path)
		req.SetBasicAuth("user2", owner)
		MakeRequest(t, req, http.StatusOK)
		MakeRequest(t, NewRequest(t, "GET", path).AddTokenAuth(owner), http.StatusOK)

		resp := MakeRequest(t, NewRequest(t, "GET", path).AddTokenAuth("not-a-token"), http.StatusUnauthorized)
		var v map[string]any
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &v))
		_, exception := errorOf(t, v)
		assert.Equal(t, "com.atlassian.bitbucket.AuthorisationException", exception)

		// the native token scopes apply
		orgOnly := getUserToken(t, "user2", auth_model.AccessTokenScopeReadOrganization)
		resp = MakeRequest(t, NewRequest(t, "GET", path).AddTokenAuth(orgOnly), http.StatusForbidden)
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &v))
		_, exception = errorOf(t, v)
		assert.Equal(t, "com.atlassian.bitbucket.AuthorisationException", exception)
		repoOnly := getUserToken(t, "user2", auth_model.AccessTokenScopeReadRepository)
		MakeRequest(t, NewRequest(t, "GET", "/rest/api/1.0/projects").AddTokenAuth(repoOnly), http.StatusForbidden)
		// a token limited to public repositories sees only those
		public := getUserToken(t, "user2", append(slices.Clone(readScopes), auth_model.AccessTokenScopePublicOnly)...)
		assert.Equal(t, []any{"site", "web"}, field(page(t, get(t, public, "/rest/api/1.0/projects/PLAT/repos", http.StatusOK), "repository", "description"), "slug"))
	})

	t.Run("not supported", func(t *testing.T) {
		for _, path := range []string{"/rest/api/1.0/projects/PLAT/repos/repo3/pull-requests", "/rest/build-status/1.0/commits/abc", "/rest/api/1.0/dashboard/pull-requests"} {
			message, exception := errorOf(t, get(t, owner, path, http.StatusNotFound))
			assert.Contains(t, message, "not supported by gitdepo", path)
			assert.Equal(t, "com.atlassian.bitbucket.NoSuchEntityException", exception)
		}
	})
}

func toMaps(v any) []map[string]any {
	out := []map[string]any{}
	for _, e := range v.([]any) {
		out = append(out, e.(map[string]any))
	}
	return out
}
