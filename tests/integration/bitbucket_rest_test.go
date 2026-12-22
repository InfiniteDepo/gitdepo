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
	"time"

	"forgejo.org/models"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/json"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/routers/api/v1/bitbucket"
	repo_service "forgejo.org/services/repository"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/services/usergroup"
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

	send := func(t *testing.T, method, token, path string, body any, status int) map[string]any {
		t.Helper()
		req := NewRequestWithJSON(t, method, path, body)
		if token != "" {
			req.AddTokenAuth(token)
		}
		resp := MakeRequest(t, req, status)
		if resp.Body.Len() == 0 {
			return nil
		}
		var v map[string]any
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &v), resp.Body.String())
		return v
	}
	// sendPassword sends a request with the password, which no write accepts
	sendPassword := func(t *testing.T, method, path string, body any) {
		t.Helper()
		req := NewRequestWithJSON(t, method, path, body)
		req.SetBasicAuth("user2", userPassword)
		var v map[string]any
		require.NoError(t, json.Unmarshal(MakeRequest(t, req, http.StatusUnauthorized).Body.Bytes(), &v))
		message, exception := errorOf(t, v)
		assert.Equal(t, "com.atlassian.bitbucket.AuthorisationException", exception)
		assert.Contains(t, message, "access token")
	}
	writer := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository)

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

	t.Run("files", func(t *testing.T) {
		base := "/rest/api/1.0/projects/PLAT/repos/repo3"
		dirOptional := []string{"nextPageStart", "extension", "size"}
		v := get(t, owner, base+"/browse", http.StatusOK)
		bitbucketShape(t, "browse", bitbucketExample(t, "browse-directory"), v, dirOptional...)
		children := toMaps(v["children"].(map[string]any)["values"])
		names := []any{}
		for _, c := range children {
			names = append(names, c["path"].(map[string]any)["toString"])
		}
		assert.Equal(t, []any{"doc", "README.md", "a.txt", "b.txt"}, names)
		assert.Equal(t, []any{"DIRECTORY", "FILE", "FILE", "FILE"}, field(children, "type"))
		assert.Equal(t, "feature", v["revision"])
		v = get(t, owner, base+"/browse/doc?at=master", http.StatusOK)
		bitbucketShape(t, "browse", bitbucketExample(t, "browse-directory"), v, dirOptional...)
		assert.Equal(t, "doc", v["path"].(map[string]any)["toString"])
		assert.Equal(t, "doc.md", toMaps(v["children"].(map[string]any)["values"])[0]["path"].(map[string]any)["toString"])

		v = get(t, owner, base+"/browse/a.txt", http.StatusOK)
		bitbucketShape(t, "browse", bitbucketExample(t, "browse-file"), v, "nextPageStart", "binary")
		assert.Equal(t, []any{map[string]any{"text": "a.txt"}}, v["lines"])
		assert.Equal(t, map[string]any{"type": "FILE"}, get(t, owner, base+"/browse/a.txt?type=true", http.StatusOK))
		assert.Equal(t, map[string]any{"type": "DIRECTORY"}, get(t, owner, base+"/browse/doc?type=true", http.StatusOK))
		assert.Equal(t, map[string]any{"size": float64(5)}, get(t, owner, base+"/browse/a.txt?size=true", http.StatusOK))

		// paths are cleaned, and paging can't overflow
		assert.Equal(t, []any{map[string]any{"text": "a.txt"}}, get(t, owner, base+"/browse/doc/../a.txt", http.StatusOK)["lines"])
		huge := "?start=9223372036854775807&limit=1000"
		assert.Empty(t, get(t, owner, base+"/browse"+huge, http.StatusOK)["children"].(map[string]any)["values"])
		assert.Empty(t, get(t, owner, base+"/browse/a.txt"+huge, http.StatusOK)["lines"])
		assert.Empty(t, get(t, owner, base+"/files"+huge, http.StatusOK)["values"])
		assert.Empty(t, get(t, owner, base+"/compare/changes"+huge+"&from=feature&to=master", http.StatusOK)["values"])
		for _, path := range []string{base + "/tags" + huge, base + "/commits" + huge, base + "/branches" + huge, "/rest/build-status/1.0/commits/" + head.ID.String() + huge} {
			assert.Empty(t, get(t, owner, path, http.StatusOK)["values"], path)
		}

		for _, path := range []string{"/browse/a.txt?at=master", "/browse/nope", "/browse/doc/../x/", "/files/a.txt", "/raw/doc", "/raw/nope"} {
			_, exception := errorOf(t, get(t, owner, base+path, http.StatusNotFound))
			assert.Equal(t, "com.atlassian.bitbucket.content.NoSuchPathException", exception, path)
		}
		// a private repository answers like a missing one
		_, exception := errorOf(t, get(t, other, base+"/browse", http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.repository.NoSuchRepositoryException", exception)

		v = get(t, owner, base+"/files", http.StatusOK)
		bitbucketShape(t, "page", bitbucketExample(t, "page"), v, "nextPageStart")
		assert.Equal(t, []any{"README.md", "a.txt", "b.txt", "doc/doc.md"}, v["values"])
		v = get(t, owner, base+"/files/doc?at=master&limit=1", http.StatusOK)
		assert.Equal(t, []any{"doc.md"}, v["values"])
		assert.Equal(t, true, v["isLastPage"])
		v = get(t, owner, base+"/files?limit=2&start=1", http.StatusOK)
		assert.Equal(t, []any{"a.txt", "b.txt"}, v["values"])
		assert.EqualValues(t, 3, v["nextPageStart"])

		resp := MakeRequest(t, NewRequest(t, "GET", base+"/raw/a.txt").AddTokenAuth(owner), http.StatusOK)
		assert.Equal(t, "a.txt", resp.Body.String())
		resp = MakeRequest(t, NewRequest(t, "GET", base+"/raw/doc/doc.md?at=master").AddTokenAuth(owner), http.StatusOK)
		assert.NotEmpty(t, resp.Body.String())
	})

	t.Run("diff and compare", func(t *testing.T) {
		base := "/rest/api/1.0/projects/PLAT/repos/repo3"
		changes := func(path string) []any {
			t.Helper()
			values := page(t, get(t, owner, base+path, http.StatusOK), "change", "srcPath", "extension")
			out := []any{}
			for _, c := range values {
				out = append(out, c["type"].(string)+" "+c["path"].(map[string]any)["toString"].(string))
			}
			return out
		}
		assert.Equal(t, []any{"ADD b.txt"}, changes("/commits/"+head.ID.String()+"/changes"))
		assert.Equal(t, []any{"ADD a.txt", "ADD b.txt"}, changes("/commits/feature/changes?since=master"))
		assert.Equal(t, []any{"ADD a.txt", "ADD b.txt"}, changes("/changes?until=feature&since=master"))
		assert.Equal(t, []any{"ADD a.txt", "ADD b.txt"}, changes("/compare/changes?from=feature&to=master"))
		assert.Equal(t, []any{"ADD a.txt"}, changes("/compare/changes?from=feature&to=master&limit=1"))
		// a root commit is compared with the empty tree
		assert.Equal(t, []any{"ADD README.md", "ADD doc/doc.md"}, changes("/commits/2a47ca4b614a9f5a43abbd5ad851a54a616ffee6/changes"))

		diffOptional := []string{"source", "destination", "context", "binary", "extension"}
		v := get(t, owner, base+"/commits/"+head.ID.String()+"/diff", http.StatusOK)
		bitbucketShape(t, "diff", bitbucketExample(t, "diff"), v, diffOptional...)
		assert.Equal(t, head.ID.String(), v["toHash"])
		assert.EqualValues(t, 10, v["contextLines"])
		diffs := toMaps(v["diffs"])
		require.Len(t, diffs, 1)
		assert.Nil(t, diffs[0]["source"])
		assert.Equal(t, "b.txt", diffs[0]["destination"].(map[string]any)["toString"])
		hunk := toMaps(diffs[0]["hunks"])[0]
		segment := toMaps(hunk["segments"])[0]
		assert.Equal(t, "ADDED", segment["type"])
		assert.Equal(t, []map[string]any{{"source": float64(0), "destination": float64(1), "line": "b.txt", "truncated": false}}, toMaps(segment["lines"]))

		count := func(path string) int {
			t.Helper()
			v := get(t, owner, base+path, http.StatusOK)
			bitbucketShape(t, "diff", bitbucketExample(t, "diff"), v, diffOptional...)
			return len(v["diffs"].([]any))
		}
		assert.Equal(t, 0, count("/commits/"+head.ID.String()+"/diff/a.txt"))
		assert.Equal(t, 2, count("/diff?until=feature&since=master"))
		assert.Equal(t, 1, count("/diff/a.txt?until=feature&since=master&contextLines=0&whitespace=ignore-all"))
		assert.Equal(t, 1, count("/compare/diff/b.txt?from=feature&to=master"))
		assert.Equal(t, 0, count("/compare/diff?from=master&to=feature"))

		v = get(t, owner, base+"/compare/commits?from=feature&to=master", http.StatusOK)
		assert.Equal(t, []any{head.ID.String(), head.Parents[0].String()}, field(page(t, v, "commit"), "id"))

		for path, exception := range map[string]string{
			"/diff":            "com.atlassian.bitbucket.validation.ArgumentValidationException",
			"/compare/changes": "com.atlassian.bitbucket.validation.ArgumentValidationException",
			"/compare/commits?from=feature&fromRepo=x": "com.atlassian.bitbucket.validation.ArgumentValidationException",
		} {
			_, got := errorOf(t, get(t, owner, base+path, http.StatusBadRequest))
			assert.Equal(t, exception, got, path)
		}
		_, exception := errorOf(t, get(t, owner, base+"/compare/diff?from=nope", http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.commit.NoSuchCommitException", exception)
	})

	t.Run("build status", func(t *testing.T) {
		base := "/rest/api/1.0/projects/PLAT/repos/repo3/commits/"
		writer := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeReadOrganization)
		otherWriter := getUserToken(t, "user5", auth_model.AccessTokenScopeWriteRepository)
		build := map[string]any{"key": "ci", "state": "SUCCESSFUL", "url": "https://ci.example.org/1", "name": "CI", "description": "unit tests", "ref": "refs/heads/feature"}
		send(t, "POST", writer, base+"feature/builds", build, http.StatusNoContent)
		v := get(t, owner, base+head.ID.String()+"/builds?key=ci", http.StatusOK)
		bitbucketShape(t, "build", bitbucketExample(t, "build-status"), v, "ref", "parent", "buildNumber", "duration", "testResults")
		assert.Equal(t, "SUCCESSFUL", v["state"])
		assert.Equal(t, "PLAT", v["projectKey"])
		assert.Equal(t, "repo3", v["repositorySlug"])
		assert.Equal(t, "https://ci.example.org/1", v["url"])
		// stored as a commit status, so branch protection and the UI see it
		status := unittest.AssertExistsAndLoadBean(t, &git_model.CommitStatus{RepoID: 3, SHA: head.ID.String(), Context: "ci"})
		assert.Equal(t, "success", string(status.State))

		build["state"] = "UNKNOWN"
		send(t, "POST", writer, base+head.ID.String()+"/builds", build, http.StatusNoContent)
		assert.Equal(t, "UNKNOWN", get(t, owner, base+head.ID.String()+"/builds?key=ci", http.StatusOK)["state"])
		build["state"] = "SUCCESSFUL"
		send(t, "POST", writer, base+head.ID.String()+"/builds", build, http.StatusNoContent)

		for _, bad := range []map[string]any{{"key": "ci", "state": "DONE", "url": "https://ci.example.org"}, {"state": "FAILED", "url": "x"}, {"key": "ci", "state": "FAILED"}, {"key": "ci", "state": "FAILED", "url": "x", "ref": "main"}} {
			_, exception := errorOf(t, send(t, "POST", writer, base+head.ID.String()+"/builds", bad, http.StatusBadRequest))
			assert.Equal(t, "com.atlassian.bitbucket.validation.ArgumentValidationException", exception, bad)
		}
		// writes need write access, the write scope and an access token (never a password a browser could send)
		send(t, "POST", owner, base+head.ID.String()+"/builds", build, http.StatusForbidden)
		send(t, "POST", otherWriter, base+head.ID.String()+"/builds", build, http.StatusNotFound)
		send(t, "POST", "", base+head.ID.String()+"/builds", build, http.StatusNotFound)
		send(t, "POST", "", "/rest/api/1.0/projects/PLAT/repos/site/commits/main/builds", build, http.StatusUnauthorized)
		req := NewRequestWithJSON(t, "POST", base+head.ID.String()+"/builds", build)
		req.SetBasicAuth("user2", userPassword)
		v = map[string]any{}
		require.NoError(t, json.Unmarshal(MakeRequest(t, req, http.StatusUnauthorized).Body.Bytes(), &v))
		message, exception := errorOf(t, v)
		assert.Equal(t, "com.atlassian.bitbucket.AuthorisationException", exception)
		assert.Contains(t, message, "access token")

		_, exception = errorOf(t, get(t, owner, base+head.ID.String()+"/builds?key=nope", http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.NoSuchEntityException", exception)
		errorOf(t, get(t, owner, base+head.ID.String()+"/builds", http.StatusBadRequest))

		legacy := "/rest/build-status/1.0/commits/"
		// the legacy endpoint finds the commit in every repository the caller can read
		v = get(t, owner, legacy+head.ID.String(), http.StatusOK)
		values := page(t, v, "build-status", "description", "ref", "parent", "buildNumber", "duration", "testResults")
		assert.Equal(t, []any{"ci"}, field(values, "key"))
		assert.Empty(t, get(t, other, legacy+head.ID.String(), http.StatusOK)["values"])
		assert.Empty(t, get(t, "", legacy+head.ID.String(), http.StatusOK)["values"])
		stats := get(t, owner, legacy+"stats/"+head.ID.String(), http.StatusOK)
		bitbucketShape(t, "stats", bitbucketExample(t, "build-stats"), stats)
		assert.EqualValues(t, 1, stats["successful"])
		assert.EqualValues(t, 0, get(t, other, legacy+"stats/"+head.ID.String(), http.StatusOK)["successful"])
		// several commits at once, a read sent as POST: a read token is enough
		multi := send(t, "POST", owner, legacy+"stats", []string{head.ID.String(), strings.Repeat("a", 40)}, http.StatusOK)
		assert.EqualValues(t, 1, multi[head.ID.String()].(map[string]any)["successful"])
		assert.EqualValues(t, 0, multi[strings.Repeat("a", 40)].(map[string]any)["successful"])
		errorOf(t, send(t, "POST", owner, legacy+"stats", []string{"main"}, http.StatusBadRequest))

		// a legacy write goes to the repositories whose branch head is the commit and the caller can write
		send(t, "POST", writer, legacy+head.ID.String(), map[string]any{"key": "legacy", "state": "FAILED", "url": "https://ci.example.org/2"}, http.StatusNoContent)
		assert.Equal(t, "FAILED", get(t, owner, base+head.ID.String()+"/builds?key=legacy", http.StatusOK)["state"])
		v = get(t, owner, legacy+head.ID.String()+"?orderBy=STATUS", http.StatusOK)
		assert.Equal(t, []any{"legacy", "ci"}, field(page(t, v, "build-status", "description", "ref", "parent", "buildNumber", "duration", "testResults"), "key"))
		errorOf(t, send(t, "POST", writer, legacy+head.ID.String(), map[string]any{"key": "legacy", "state": "CANCELLED", "url": "x"}, http.StatusBadRequest))
		_, exception = errorOf(t, send(t, "POST", writer, legacy+head.Parents[0].String(), map[string]any{"key": "legacy", "state": "FAILED", "url": "x"}, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.commit.NoSuchCommitException", exception)
		send(t, "POST", otherWriter, legacy+head.ID.String(), map[string]any{"key": "legacy", "state": "FAILED", "url": "x"}, http.StatusNotFound)
		send(t, "POST", owner, legacy+head.ID.String(), map[string]any{"key": "legacy", "state": "FAILED", "url": "x"}, http.StatusForbidden)
		errorOf(t, get(t, owner, legacy+"main", http.StatusBadRequest))

		// deleting needs repository admin
		send(t, "DELETE", otherWriter, base+head.ID.String()+"/builds?key=legacy", nil, http.StatusNotFound)
		send(t, "DELETE", writer, base+head.ID.String()+"/builds?key=legacy", nil, http.StatusNoContent)
		errorOf(t, get(t, owner, base+head.ID.String()+"/builds?key=legacy", http.StatusNotFound))
		assert.Equal(t, []any{"ci"}, field(toMaps(get(t, owner, legacy+head.ID.String(), http.StatusOK)["values"]), "key"))
		send(t, "DELETE", writer, base+head.ID.String()+"/builds?key=ci", nil, http.StatusNoContent)
		unittest.AssertNotExistsBean(t, &git_model.CommitStatusSummary{RepoID: 3, SHA: head.ID.String()})

		// read-only maintenance refuses build status writes, but not the stats read sent as POST
		defer setMaintenance(t, setting.MaintenanceReadOnly, time.Time{})()
		send(t, "POST", owner, legacy+"stats", []string{head.ID.String()}, http.StatusOK)
		send(t, "POST", writer, base+head.ID.String()+"/builds", build, http.StatusServiceUnavailable)
		send(t, "POST", writer, legacy+head.ID.String(), build, http.StatusServiceUnavailable)
	})

	t.Run("legacy build status across repositories", func(t *testing.T) {
		legacy := "/rest/build-status/1.0/commits/" + head.ID.String()
		build := map[string]any{"key": "legacy", "state": "SUCCESSFUL", "url": "https://ci.example.org/3"}
		post := func(t *testing.T, token string, status int) map[string]any {
			t.Helper()
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", legacy, build).AddTokenAuth(token), status)
			v := map[string]any{}
			if resp.Body.Len() > 0 {
				require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &v))
			}
			return v
		}
		user10 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 10})
		require.NoError(t, repo_module.AddCollaborator(ctx, repo3, user10, perm.AccessModeWrite))
		reader := getUserToken(t, "user10", auth_model.AccessTokenScopeReadRepository)
		writer10 := getUserToken(t, "user10", auth_model.AccessTokenScopeWriteRepository)

		// the cap counts only repositories the caller can see: a status in user2's private repo2, first by ID, doesn't
		// hide the one in repo3
		require.NoError(t, db.Insert(ctx, &git_model.CommitStatus{RepoID: 2, Index: 1, SHA: head.ID.String(), Context: "elsewhere", State: "success"}))
		resetCap := test.MockVariableValue(&bitbucket.MaxLegacyRepos, 1)
		post(t, writer10, http.StatusNoContent)
		assert.Equal(t, []any{"legacy"}, field(toMaps(get(t, reader, legacy, http.StatusOK)["values"]), "key"))
		assert.EqualValues(t, 1, get(t, reader, "/rest/build-status/1.0/commits/stats/"+head.ID.String(), http.StatusOK)["successful"])
		resetCap()

		// a fork has the same branch head: a legacy write never goes into several repositories
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		fork, err := repo_service.ForkRepositoryAndUpdates(ctx, user2, user2, repo_service.ForkRepoOptions{BaseRepo: repo3, Name: "repo3-fork"})
		require.NoError(t, err)
		unittest.AssertExistsAndLoadBean(t, &git_model.Branch{RepoID: fork.ID, Name: "feature", CommitID: head.ID.String()})
		writer := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)
		message, exception := errorOf(t, post(t, writer, http.StatusConflict))
		assert.Equal(t, "com.atlassian.bitbucket.validation.ArgumentValidationException", exception)
		assert.Contains(t, message, "/rest/api/1.0/projects/{projectKey}/repos/{repositorySlug}/commits/"+head.ID.String()+"/builds")
		unittest.AssertNotExistsBean(t, &git_model.CommitStatus{RepoID: fork.ID})
		// user10 can write only repo3, so the commit names one repository there
		post(t, writer10, http.StatusNoContent)

		// an auditor reads the statuses of every repository, also user2's private repo2
		auditor := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 12})
		assert.Empty(t, get(t, getUserToken(t, "user12", auth_model.AccessTokenScopeReadRepository), legacy, http.StatusOK)["values"])
		auditor.IsAuditor = true
		require.NoError(t, user_model.UpdateUserCols(ctx, auditor, "is_auditor"))
		auditorToken := getUserToken(t, "user12", auth_model.AccessTokenScopeReadRepository)
		assert.ElementsMatch(t, []any{"legacy", "elsewhere"}, field(toMaps(get(t, auditorToken, legacy, http.StatusOK)["values"]), "key"))
		assert.EqualValues(t, 2, get(t, auditorToken, "/rest/build-status/1.0/commits/stats/"+head.ID.String(), http.StatusOK)["successful"])
	})

	t.Run("branch-utils", func(t *testing.T) {
		utils := "/rest/branch-utils/1.0/projects/PLAT/repos/repo3/branches"
		v := send(t, "POST", writer, utils, map[string]any{"name": "topic", "startPoint": head.ID.String()}, http.StatusCreated)
		bitbucketShape(t, "branch", bitbucketExample(t, "branch"), v)
		assert.Equal(t, "refs/heads/topic", v["id"])
		assert.Equal(t, head.ID.String(), v["latestCommit"])
		assert.Equal(t, false, v["isDefault"])
		_, exception := errorOf(t, send(t, "POST", writer, utils, map[string]any{"name": "topic"}, http.StatusConflict))
		assert.Equal(t, "com.atlassian.bitbucket.validation.ArgumentValidationException", exception)
		// the core API's create, from a ref name; the start point defaults to the default branch
		v = send(t, "POST", writer, "/rest/api/1.0/projects/PLAT/repos/repo3/branches",
			map[string]any{"name": "refs/heads/topic2", "startPoint": "refs/heads/feature", "message": "ignored"}, http.StatusOK)
		assert.Equal(t, "topic2", v["displayId"])
		assert.Equal(t, head.ID.String(), send(t, "POST", writer, utils, map[string]any{"name": "topic3"}, http.StatusCreated)["latestCommit"])
		errorOf(t, send(t, "POST", writer, utils, map[string]any{"name": "bad..name"}, http.StatusBadRequest))
		errorOf(t, send(t, "POST", writer, utils, map[string]any{"name": ""}, http.StatusBadRequest))
		_, exception = errorOf(t, send(t, "POST", writer, utils, map[string]any{"name": "x", "startPoint": "nope"}, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.commit.NoSuchCommitException", exception)

		// writes need write access, the write scope and an access token
		send(t, "POST", owner, utils, map[string]any{"name": "x"}, http.StatusForbidden)
		otherWriter := getUserToken(t, "user5", auth_model.AccessTokenScopeWriteRepository)
		send(t, "POST", otherWriter, utils, map[string]any{"name": "x"}, http.StatusNotFound)
		send(t, "DELETE", otherWriter, utils, map[string]any{"name": "topic"}, http.StatusNotFound)
		sendPassword(t, "POST", utils, map[string]any{"name": "x"})
		sendPassword(t, "DELETE", utils, map[string]any{"name": "topic"})

		exists := func(name string) bool {
			return gitRepo.IsBranchExist(name)
		}
		send(t, "DELETE", writer, utils, map[string]any{"name": "topic", "dryRun": true}, http.StatusNoContent)
		assert.True(t, exists("topic"))
		send(t, "DELETE", writer, utils, map[string]any{"name": "topic", "endPoint": head.Parents[0].String()}, http.StatusConflict)
		send(t, "DELETE", writer, utils, map[string]any{"name": "refs/heads/topic", "endPoint": head.ID.String()}, http.StatusNoContent)
		assert.False(t, exists("topic"))
		_, exception = errorOf(t, send(t, "DELETE", writer, utils, map[string]any{"name": "topic"}, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.repository.NoSuchBranchException", exception)
		message, _ := errorOf(t, send(t, "DELETE", writer, utils, map[string]any{"name": "feature"}, http.StatusBadRequest))
		assert.Contains(t, message, "default branch")

		// a protected branch is refused, also in a dry run
		require.NoError(t, git_model.UpdateProtectBranch(ctx, repo3, &git_model.ProtectedBranch{RepoID: repo3.ID, RuleName: "topic*"}, git_model.WhitelistOptions{}))
		for _, dry := range []bool{true, false} {
			message, _ = errorOf(t, send(t, "DELETE", writer, utils, map[string]any{"name": "topic2", "dryRun": dry}, http.StatusForbidden))
			assert.Contains(t, message, "protected")
		}
		assert.True(t, exists("topic2"))
		require.NoError(t, git_model.DeleteProtectedBranch(ctx, repo3, unittest.AssertExistsAndLoadBean(t, &git_model.ProtectedBranch{RepoID: repo3.ID, RuleName: "topic*"}).ID, false))
		for _, name := range []string{"topic2", "topic3"} {
			send(t, "DELETE", writer, utils, map[string]any{"name": name}, http.StatusNoContent)
		}
	})

	t.Run("repository search", func(t *testing.T) {
		search := func(token, query string) []any {
			t.Helper()
			return field(page(t, get(t, token, "/rest/api/1.0/repos"+query, http.StatusOK), "repository", "description"), "slug")
		}
		assert.Equal(t, []any{"repo3", "repo5", "site", "web"}, search(owner, ""))
		assert.Equal(t, []any{"site", "web"}, search(other, ""))
		assert.Equal(t, []any{"site", "web"}, search("", ""))
		assert.Equal(t, []any{"repo3", "repo5"}, search(owner, "?name=REPO"))
		assert.Equal(t, []any{"repo3", "site", "web"}, search(owner, "?projectkey=plat"))
		assert.Equal(t, []any{"web"}, search(owner, "?projectkey=ORG3~PLATFORM&name=we"))
		assert.Equal(t, []any{}, search(owner, "?projectkey=NOPE"))
		assert.Equal(t, []any{"repo5"}, search(owner, "?projectname=HID"))
		assert.Equal(t, []any{"site", "web"}, search(owner, "?visibility=public"))
		assert.Equal(t, []any{"repo3", "repo5"}, search(owner, "?visibility=private"))
		assert.Equal(t, []any{}, search(owner, "?archived=ARCHIVED"))
		assert.Equal(t, []any{"repo3", "repo5", "site", "web"}, search(owner, "?archived=all&state=AVAILABLE"))
		assert.Equal(t, []any{}, search(owner, "?state=INITIALISING"))
		assert.Equal(t, []any{"repo3", "repo5", "site", "web"}, search(owner, "?permission=REPO_ADMIN"))
		assert.Equal(t, []any{"site", "web"}, search(other, "?permission=REPO_READ"))
		assert.Equal(t, []any{}, search(other, "?permission=REPO_WRITE"))
		assert.Equal(t, []any{}, search("", "?permission=REPO_READ"))
		// with a permission, every value of the page is checked: pages may be short, nextPageStart counts candidates
		v := get(t, other, "/rest/api/1.0/repos?permission=REPO_WRITE&limit=1", http.StatusOK)
		assert.Equal(t, false, v["isLastPage"])
		assert.EqualValues(t, 1, v["nextPageStart"])
		assert.EqualValues(t, 100, get(t, owner, "/rest/api/1.0/repos?permission=REPO_READ&limit=500", http.StatusOK)["limit"])
		v = get(t, owner, "/rest/api/1.0/repos?limit=2&start=1", http.StatusOK)
		assert.Equal(t, []any{"repo5", "site"}, field(page(t, v, "repository", "description"), "slug"))
		assert.EqualValues(t, 3, v["nextPageStart"])
		for _, query := range []string{"?visibility=x", "?archived=x", "?state=OFFLINE", "?permission=PROJECT_READ"} {
			errorOf(t, get(t, owner, "/rest/api/1.0/repos"+query, http.StatusBadRequest))
		}
	})

	t.Run("project and repository administration", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Repository.DefaultBranchProtection, true)()
		bumpSettingsRevision(t)
		v := send(t, "POST", writer, "/rest/api/1.0/projects", map[string]any{"key": "ORG3~TOOLS", "name": "Tools", "description": "Tooling"}, http.StatusCreated)
		bitbucketShape(t, "project", bitbucketExample(t, "project"), v)
		assert.Equal(t, "ORG3~TOOLS", v["key"])
		assert.Equal(t, "Tools", v["name"])
		assert.Equal(t, "Tooling", v["description"])
		send(t, "POST", writer, "/rest/api/1.0/projects", map[string]any{"key": "org3~tools"}, http.StatusConflict)
		for _, bad := range []map[string]any{{"key": "TOOLS"}, {"key": "NOORG~X"}, {"key": "ORG3~X", "name": "Y"}, {}} {
			errorOf(t, send(t, "POST", writer, "/rest/api/1.0/projects", bad, http.StatusBadRequest))
		}
		// an organization owner's write, with the write scope and an access token
		otherWriter := getUserToken(t, "user5", auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository)
		send(t, "POST", otherWriter, "/rest/api/1.0/projects", map[string]any{"key": "ORG3~MINE"}, http.StatusForbidden)
		send(t, "POST", owner, "/rest/api/1.0/projects", map[string]any{"key": "ORG3~MINE"}, http.StatusForbidden)
		sendPassword(t, "POST", "/rest/api/1.0/projects", map[string]any{"key": "ORG3~MINE"})
		repoLimited := getUserToken(t, "user2", append([]auth_model.AccessTokenScope{auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository}, auth_model.AccessTokenScopePublicOnly)...)
		send(t, "POST", repoLimited, "/rest/api/1.0/projects", map[string]any{"key": "ORG3~MINE"}, http.StatusForbidden)

		// a grant before the project is renamed
		send(t, "PUT", writer, "/rest/api/1.0/projects/ORG3~TOOLS/permissions/users?name=user4&permission=PROJECT_READ", nil, http.StatusNoContent)

		// the key follows the name: 201 says it changed
		v = send(t, "PUT", writer, "/rest/api/1.0/projects/ORG3~TOOLS", map[string]any{"description": "Tools and scripts"}, http.StatusOK)
		assert.Equal(t, "Tools and scripts", v["description"])
		assert.Equal(t, "ORG3~TOOLS", v["key"])
		v = send(t, "PUT", writer, "/rest/api/1.0/projects/ORG3~TOOLS", map[string]any{"name": "devtools", "key": "ORG3~DEVTOOLS"}, http.StatusCreated)
		assert.Equal(t, "ORG3~DEVTOOLS", v["key"])
		errorOf(t, send(t, "PUT", writer, "/rest/api/1.0/projects/ORG3~DEVTOOLS", map[string]any{"key": "OTHER"}, http.StatusBadRequest))
		send(t, "PUT", writer, "/rest/api/1.0/projects/ORG3~TOOLS", map[string]any{}, http.StatusNotFound)
		send(t, "PUT", otherWriter, "/rest/api/1.0/projects/ORG3~DEVTOOLS", map[string]any{"description": "x"}, http.StatusNotFound)
		send(t, "PUT", otherWriter, "/rest/api/1.0/projects/PLAT", map[string]any{"description": "x"}, http.StatusForbidden)
		sendPassword(t, "DELETE", "/rest/api/1.0/projects/ORG3~DEVTOOLS", nil)

		// the grant teams are found by their link, not their name: after the rename the list, a downgrade and a revoke
		// still reach the grant
		projectUsers := "/rest/api/1.0/projects/ORG3~DEVTOOLS/permissions/users"
		userGrants := func(t *testing.T, path string) []string {
			t.Helper()
			out := []string{}
			for _, v := range page(t, get(t, writer, path, http.StatusOK), "permitted-user", "emailAddress") {
				out = append(out, v["user"].(map[string]any)["name"].(string)+" "+v["permission"].(string))
			}
			return out
		}
		assert.Equal(t, []string{"user4 PROJECT_READ"}, userGrants(t, projectUsers))
		send(t, "PUT", writer, projectUsers+"?name=user4&permission=PROJECT_WRITE", nil, http.StatusNoContent)
		assert.Equal(t, []string{"user4 PROJECT_WRITE"}, userGrants(t, projectUsers))
		tm := unittest.AssertExistsAndLoadBean(t, &organization.Team{OrgID: 3, LowerName: "tools-read"})
		member, err := organization.IsTeamMember(ctx, 3, tm.ID, 4)
		require.NoError(t, err)
		assert.False(t, member)
		send(t, "DELETE", writer, projectUsers+"?name=user4", nil, http.StatusNoContent)
		assert.Empty(t, userGrants(t, projectUsers))
		// the read grant reuses the renamed project's team
		send(t, "PUT", writer, projectUsers+"?name=user4&permission=PROJECT_READ", nil, http.StatusNoContent)
		assert.Equal(t, []string{"user4 PROJECT_READ"}, userGrants(t, projectUsers))
		unittest.AssertNotExistsBean(t, &organization.Team{OrgID: 3, LowerName: "devtools-read"})

		// a repository in the project, with the default branch protection the organization's new repositories get
		repos := "/rest/api/1.0/projects/ORG3~DEVTOOLS/repos"
		v = send(t, "POST", writer, repos, map[string]any{"name": "cli", "scmId": "git", "description": "The CLI", "defaultBranch": "main"}, http.StatusCreated)
		bitbucketShape(t, "repository", bitbucketExample(t, "repository"), v)
		assert.Equal(t, "cli", v["slug"])
		assert.Equal(t, false, v["public"])
		assert.Equal(t, "ORG3~DEVTOOLS", v["project"].(map[string]any)["key"])
		cli := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: int64(v["id"].(float64))})
		assert.Equal(t, "devtools", cli.GroupName)
		rule := unittest.AssertExistsAndLoadBean(t, &git_model.ProtectedBranch{RepoID: cli.ID, RuleName: "main"})
		assert.True(t, rule.DefaultBranchProtection)
		send(t, "POST", writer, repos, map[string]any{"name": "CLI"}, http.StatusConflict)
		errorOf(t, send(t, "POST", writer, repos, map[string]any{"name": "bad name!"}, http.StatusBadRequest))
		errorOf(t, send(t, "POST", writer, repos, map[string]any{"name": "hg", "scmId": "hg"}, http.StatusBadRequest))
		send(t, "POST", otherWriter, "/rest/api/1.0/projects/PLAT/repos", map[string]any{"name": "mine"}, http.StatusForbidden)
		sendPassword(t, "POST", repos, map[string]any{"name": "mine"})
		// a project is organization-wide: not for a token limited to public or specific repositories
		send(t, "POST", repoLimited, "/rest/api/1.0/projects/PLAT/repos", map[string]any{"name": "mine"}, http.StatusForbidden)
		// the native create option's rules
		for _, bad := range []map[string]any{
			{"name": "mine", "defaultBranch": "a..b"},
			{"name": "mine", "defaultBranch": strings.Repeat("b", 101)},
			{"name": "mine", "description": strings.Repeat("d", 2049)},
			{"name": strings.Repeat("n", 101)},
		} {
			errorOf(t, send(t, "POST", writer, repos, bad, http.StatusBadRequest))
		}
		unittest.AssertNotExistsBean(t, &repo_model.Repository{OwnerID: 3, LowerName: "mine"})

		// repository group grants, found by their link after a rename and moves
		require.NoError(t, usergroup.CreateGroup(ctx, &organization.UserGroup{Name: "ops"}))
		send(t, "PUT", writer, repos+"/cli/permissions/groups?name=ops&permission=REPO_READ", nil, http.StatusNoContent)

		// update: name, description, visibility; a project key moves it within the organization
		path := repos + "/cli"
		v = send(t, "PUT", writer, path, map[string]any{"name": "cli2", "description": "The new CLI", "public": true}, http.StatusCreated)
		assert.Equal(t, "cli2", v["slug"])
		assert.Equal(t, "The new CLI", v["description"])
		assert.Equal(t, true, v["public"])
		path = repos + "/cli2"
		assert.Equal(t, false, send(t, "PUT", writer, path, map[string]any{"public": false}, http.StatusCreated)["public"])
		v = send(t, "PUT", writer, path, map[string]any{"project": map[string]any{"key": "plat"}}, http.StatusCreated)
		assert.Equal(t, "PLAT", v["project"].(map[string]any)["key"])
		path = "/rest/api/1.0/projects/PLAT/repos/cli2"
		v = send(t, "PUT", writer, path, map[string]any{"project": map[string]any{"key": "ORG3~DEVTOOLS"}}, http.StatusCreated)
		assert.Equal(t, "ORG3~DEVTOOLS", v["project"].(map[string]any)["key"])
		path = repos + "/cli2"
		groupGrants := func(t *testing.T) []string {
			t.Helper()
			out := []string{}
			for _, v := range page(t, get(t, writer, path+"/permissions/groups", http.StatusOK), "permitted-group") {
				out = append(out, v["group"].(map[string]any)["name"].(string)+" "+v["permission"].(string))
			}
			return out
		}
		assert.Equal(t, []string{"ops REPO_READ"}, groupGrants(t))
		send(t, "PUT", writer, path+"/permissions/groups?name=ops&permission=REPO_WRITE", nil, http.StatusNoContent)
		assert.Equal(t, []string{"ops REPO_WRITE"}, groupGrants(t))
		send(t, "DELETE", writer, path+"/permissions/groups?name=ops", nil, http.StatusNoContent)
		assert.Empty(t, groupGrants(t))

		description := func() string {
			return get(t, writer, path, http.StatusOK)["description"].(string)
		}
		_, exception := errorOf(t, send(t, "PUT", writer, path, map[string]any{"project": map[string]any{"key": "NOPE"}, "description": "x"}, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.project.NoSuchProjectException", exception)
		// a move the target refuses applies nothing: the (new) name is taken there
		send(t, "PUT", writer, path, map[string]any{"project": map[string]any{"key": "PLAT"}, "name": "repo3", "description": "moved"}, http.StatusConflict)
		assert.Equal(t, "The new CLI", description())
		// another key of the same project is no move
		send(t, "PUT", writer, "/rest/api/1.0/projects/PLAT/repos/repo3", map[string]any{"project": map[string]any{"key": "ORG3~PLATFORM"}}, http.StatusCreated)
		// the native edit option's rules
		for _, bad := range []map[string]any{{"name": strings.Repeat("n", 101)}, {"description": strings.Repeat("d", 2049)}, {"name": "bad name!"}} {
			errorOf(t, send(t, "PUT", writer, path, bad, http.StatusBadRequest))
		}
		// a repository admin who isn't an organization owner can edit but not move, and can't tell a hidden project
		// from a missing one
		cli = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: cli.ID})
		require.NoError(t, repo_module.AddCollaborator(ctx, cli, unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4}), perm.AccessModeAdmin))
		admin4 := getUserToken(t, "user4", auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository)
		for _, key := range []string{"NOPE", "PLAT"} {
			send(t, "PUT", admin4, path, map[string]any{"project": map[string]any{"key": key}, "description": "x"}, http.StatusForbidden)
		}
		send(t, "PUT", admin4, path, map[string]any{"project": map[string]any{"key": "ORG3~DEVTOOLS"}, "description": "by an admin"}, http.StatusCreated)
		assert.Equal(t, "by an admin", description())
		sendPassword(t, "PUT", path, map[string]any{"description": "x"})
		send(t, "PUT", owner, path, map[string]any{"description": "x"}, http.StatusForbidden)

		// a project with repositories can't be deleted
		send(t, "DELETE", writer, "/rest/api/1.0/projects/ORG3~DEVTOOLS", nil, http.StatusConflict)
		sendPassword(t, "DELETE", path, nil)
		send(t, "DELETE", otherWriter, path, nil, http.StatusNotFound)
		send(t, "DELETE", writer, path, nil, http.StatusAccepted)
		send(t, "GET", writer, path, nil, http.StatusNotFound)
		// the test configuration has no trash, so the repository is gone for good
		send(t, "DELETE", otherWriter, "/rest/api/1.0/projects/ORG3~DEVTOOLS", nil, http.StatusNotFound)
		send(t, "DELETE", writer, "/rest/api/1.0/projects/ORG3~DEVTOOLS", nil, http.StatusNoContent)
		send(t, "GET", writer, "/rest/api/1.0/projects/ORG3~DEVTOOLS", nil, http.StatusNotFound)
		// with its grant teams, so a project of the same name gets grants again
		unittest.AssertNotExistsBean(t, &organization.Team{OrgID: 3, LowerName: "tools-read"})
		unittest.AssertNotExistsBean(t, &organization.Team{OrgID: 3, LowerName: "devtools-write"})
		send(t, "POST", writer, "/rest/api/1.0/projects", map[string]any{"key": "ORG3~TOOLS"}, http.StatusCreated)
		send(t, "PUT", writer, "/rest/api/1.0/projects/ORG3~TOOLS/permissions/users?name=user4&permission=PROJECT_READ", nil, http.StatusNoContent)
		send(t, "DELETE", writer, "/rest/api/1.0/projects/ORG3~TOOLS", nil, http.StatusNoContent)
		unittest.AssertNotExistsBean(t, &organization.Team{OrgID: 3, LowerName: "tools-read"})
	})

	t.Run("permissions", func(t *testing.T) {
		require.NoError(t, usergroup.CreateGroup(ctx, &organization.UserGroup{Name: "devs"}))
		otherWriter := getUserToken(t, "user5", auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository)
		grants := func(t *testing.T, path, element string) []string {
			t.Helper()
			out := []string{}
			for _, v := range page(t, get(t, writer, path, http.StatusOK), element, "emailAddress") {
				var name string
				if u, ok := v["user"].(map[string]any); ok {
					name = u["name"].(string)
				} else {
					name = v["group"].(map[string]any)["name"].(string)
				}
				out = append(out, name+" "+v["permission"].(string))
			}
			return out
		}
		members := func(t *testing.T, team string) []string {
			t.Helper()
			tm := unittest.AssertExistsAndLoadBean(t, &organization.Team{OrgID: 3, LowerName: team})
			users, err := organization.GetTeamMembers(ctx, &organization.SearchMembersOptions{TeamID: tm.ID})
			require.NoError(t, err)
			out := []string{}
			for _, u := range users {
				out = append(out, u.Name)
			}
			return out
		}

		// project users: members of the project's team of that mode, as the importer creates it
		project := "/rest/api/1.0/projects/PLAT/permissions/"
		send(t, "PUT", writer, project+"users?name=user4&permission=PROJECT_WRITE", nil, http.StatusNoContent)
		assert.Equal(t, []string{"user4"}, members(t, "platform-write"))
		assert.Equal(t, []string{"user4 PROJECT_WRITE"}, grants(t, project+"users", "permitted-user"))
		send(t, "PUT", writer, project+"users?name=user4&permission=PROJECT_READ", nil, http.StatusNoContent)
		assert.Equal(t, []string{"user4"}, members(t, "platform-read"))
		assert.Empty(t, members(t, "platform-write"))
		assert.Equal(t, []string{"user4 PROJECT_READ"}, grants(t, project+"users?filter=USER", "permitted-user"))
		assert.Empty(t, grants(t, project+"users?filter=nobody", "permitted-user"))
		// project groups: links of the user group to that team; admin is granted as write, as by the importer
		send(t, "PUT", writer, project+"groups?name=devs&permission=PROJECT_ADMIN", nil, http.StatusNoContent)
		assert.Equal(t, []string{"devs PROJECT_WRITE"}, grants(t, project+"groups", "permitted-group"))
		send(t, "DELETE", writer, project+"groups?name=DEVS", nil, http.StatusNoContent)
		assert.Empty(t, grants(t, project+"groups", "permitted-group"))
		send(t, "DELETE", writer, project+"users?name=user4", nil, http.StatusNoContent)
		assert.Empty(t, grants(t, project+"users", "permitted-user"))

		// where members join by invitation, a change keeps the current grant until the invitation is accepted
		send(t, "PUT", writer, project+"users?name=user4&permission=PROJECT_READ", nil, http.StatusNoContent)
		func() {
			defer test.MockVariableValue(&setting.Service.AddMembersByInvitations, true)()
			send(t, "PUT", writer, project+"users?name=user4&permission=PROJECT_WRITE", nil, http.StatusNoContent)
		}()
		assert.Equal(t, []string{"user4"}, members(t, "platform-read"))
		assert.Empty(t, members(t, "platform-write"))
		assert.Equal(t, []string{"user4 PROJECT_READ"}, grants(t, project+"users", "permitted-user"))
		unittest.AssertExistsAndLoadBean(t, &organization.TeamInvite{TeamID: unittest.AssertExistsAndLoadBean(t, &organization.Team{OrgID: 3, LowerName: "platform-write"}).ID})

		// an inactive user's grants can be revoked, but not granted
		user4 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
		user4.IsActive = false
		require.NoError(t, user_model.UpdateUserCols(ctx, user4, "is_active"))
		send(t, "PUT", writer, project+"users?name=user4&permission=PROJECT_WRITE", nil, http.StatusNotFound)
		send(t, "DELETE", writer, project+"users?name=user4", nil, http.StatusNoContent)
		assert.Empty(t, grants(t, project+"users", "permitted-user"))
		require.NoError(t, repo_module.AddCollaborator(ctx, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3}), user4, perm.AccessModeRead))
		send(t, "DELETE", writer, "/rest/api/1.0/projects/PLAT/repos/repo3/permissions/users?name=user4", nil, http.StatusNoContent)
		unittest.AssertNotExistsBean(t, &repo_model.Collaboration{RepoID: 3, UserID: 4})
		user4.IsActive = true
		require.NoError(t, user_model.UpdateUserCols(ctx, user4, "is_active"))

		_, exception := errorOf(t, send(t, "PUT", writer, project+"users?name=nobody&permission=PROJECT_READ", nil, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.user.NoSuchUserException", exception)
		_, exception = errorOf(t, send(t, "PUT", writer, project+"groups?name=nobody&permission=PROJECT_READ", nil, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.user.NoSuchGroupException", exception)
		for _, query := range []string{"users?name=user4&permission=REPO_READ", "users?name=user4", "users?permission=PROJECT_READ"} {
			errorOf(t, send(t, "PUT", writer, project+query, nil, http.StatusBadRequest))
		}
		// a team of the grant's name with another shape is never used
		require.NoError(t, models.NewTeam(ctx, &organization.Team{OrgID: 3, Name: "hidden-read", AccessMode: perm.AccessModeRead}))
		errorOf(t, send(t, "PUT", writer, "/rest/api/1.0/projects/ORG3~HIDDEN/permissions/users?name=user4&permission=PROJECT_READ", nil, http.StatusConflict))
		// an organization owner's business, with an access token
		send(t, "GET", otherWriter, project+"users", nil, http.StatusForbidden)
		send(t, "PUT", otherWriter, project+"users?name=user5&permission=PROJECT_WRITE", nil, http.StatusForbidden)
		send(t, "PUT", owner, project+"users?name=user5&permission=PROJECT_WRITE", nil, http.StatusForbidden)
		sendPassword(t, "PUT", project+"users?name=user5&permission=PROJECT_WRITE", nil)

		// repository users: collaborators
		repository := "/rest/api/1.0/projects/PLAT/repos/repo3/permissions/"
		send(t, "PUT", writer, repository+"users?name=user4&name=user10&permission=REPO_WRITE", nil, http.StatusNoContent)
		// user2 is a collaborator in the fixtures
		assert.Equal(t, []string{"user10 REPO_WRITE", "user2 REPO_WRITE", "user4 REPO_WRITE"}, grants(t, repository+"users", "permitted-user"))
		send(t, "PUT", writer, repository+"users?name=user4&permission=REPO_READ", nil, http.StatusNoContent)
		assert.Equal(t, perm.AccessModeRead, unittest.AssertExistsAndLoadBean(t, &repo_model.Collaboration{RepoID: 3, UserID: 4}).Mode)
		send(t, "DELETE", writer, repository+"users?name=user4&name=user10", nil, http.StatusNoContent)
		unittest.AssertNotExistsBean(t, &repo_model.Collaboration{RepoID: 3, UserID: 4})
		// repository groups: a team holding only the repository
		send(t, "PUT", writer, repository+"groups?name=devs&permission=REPO_READ", nil, http.StatusNoContent)
		assert.Contains(t, grants(t, repository+"groups", "permitted-group"), "devs REPO_READ")
		team := unittest.AssertExistsAndLoadBean(t, &organization.Team{OrgID: 3, LowerName: "platform-repo3-read"})
		unittest.AssertExistsAndLoadBean(t, &organization.TeamRepo{TeamID: team.ID, RepoID: 3})
		send(t, "DELETE", writer, repository+"groups?name=devs", nil, http.StatusNoContent)
		assert.NotContains(t, grants(t, repository+"groups", "permitted-group"), "devs REPO_READ")
		errorOf(t, send(t, "PUT", writer, repository+"users?name=user4&permission=PROJECT_READ", nil, http.StatusBadRequest))
		// group grants change organization teams: the organization scope, and a token not limited to some repositories
		repoScope := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)
		send(t, "PUT", repoScope, repository+"groups?name=devs&permission=REPO_READ", nil, http.StatusForbidden)
		send(t, "DELETE", repoScope, repository+"groups?name=devs", nil, http.StatusForbidden)
		publicOnly := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopePublicOnly)
		send(t, "PUT", publicOnly, "/rest/api/1.0/projects/PLAT/repos/site/permissions/groups?name=devs&permission=REPO_READ", nil, http.StatusForbidden)
		unittest.AssertNotExistsBean(t, &organization.Team{OrgID: 3, LowerName: "platform-site-read"})
		send(t, "GET", otherWriter, repository+"users", nil, http.StatusNotFound)
		send(t, "PUT", owner, repository+"users?name=user4&permission=REPO_READ", nil, http.StatusForbidden)
		sendPassword(t, "PUT", repository+"users?name=user4&permission=REPO_READ", nil)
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
		for _, path := range []string{"/rest/api/1.0/projects/PLAT/repos/repo3/pull-requests", "/rest/branch-utils/1.0/projects/PLAT/repos/repo3/branches/info/" + head.ID.String(), "/rest/api/1.0/dashboard/pull-requests"} {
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
