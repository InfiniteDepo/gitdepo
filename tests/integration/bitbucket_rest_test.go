// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"forgejo.org/models"
	asymkey_model "forgejo.org/models/asymkey"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	webhook_model "forgejo.org/models/webhook"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/json"
	"forgejo.org/modules/ratelimit"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	webhook_module "forgejo.org/modules/webhook"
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

	t.Run("file edit", func(t *testing.T) {
		browse := "/rest/api/1.0/projects/PLAT/repos/repo3/browse/"
		// edit sends a multipart request; content is sent as a file part, or as a plain field with contentField
		edit := func(t *testing.T, token, path string, fields map[string]string, contentField bool, status int) map[string]any {
			t.Helper()
			body := &bytes.Buffer{}
			mw := multipart.NewWriter(body)
			for k, v := range fields {
				if k == "content" && !contentField {
					fw, err := mw.CreateFormFile("content", "content")
					require.NoError(t, err)
					_, err = fw.Write([]byte(v))
					require.NoError(t, err)
				} else {
					require.NoError(t, mw.WriteField(k, v))
				}
			}
			require.NoError(t, mw.Close())
			req := NewRequestWithBody(t, "PUT", browse+path, body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			if token != "" {
				req.AddTokenAuth(token)
			}
			resp := MakeRequest(t, req, status)
			var v map[string]any
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &v), resp.Body.String())
			return v
		}
		content := func(branch, path string) string {
			commit, err := gitRepo.GetBranchCommit(branch)
			require.NoError(t, err)
			text, err := commit.GetFileContent(path, 1<<20)
			require.NoError(t, err)
			return text
		}

		// a new file needs no sourceCommitId
		v := edit(t, writer, "docs/new.txt", map[string]string{"content": "one\n", "branch": "feature", "message": "Add the docs"}, false, http.StatusOK)
		bitbucketShape(t, "commit", bitbucketExample(t, "commit"), v)
		assert.Equal(t, "Add the docs", v["message"])
		assert.Equal(t, head.ID.String(), v["parents"].([]any)[0].(map[string]any)["id"])
		assert.Equal(t, "one\n", content("feature", "docs/new.txt"))
		first := v["id"].(string)

		// an existing file needs the commit it was edited at; a file changed since then is a conflict
		message, exception := errorOf(t, edit(t, writer, "docs/new.txt", map[string]string{"content": "two\n", "branch": "feature"}, false, http.StatusConflict))
		assert.Contains(t, message, "sourceCommitId")
		assert.Equal(t, "com.atlassian.bitbucket.validation.ArgumentValidationException", exception)
		v = edit(t, writer, "docs/new.txt", map[string]string{"content": "two\n", "branch": "refs/heads/feature", "sourceCommitId": first}, true, http.StatusOK)
		assert.Equal(t, "two\n", content("feature", "docs/new.txt"))
		assert.NotEmpty(t, v["message"], "a default message")
		edit(t, writer, "docs/new.txt", map[string]string{"content": "three\n", "branch": "feature", "sourceCommitId": first}, false, http.StatusConflict)
		assert.Equal(t, "two\n", content("feature", "docs/new.txt"))
		// another file changed since sourceCommitId is no conflict
		edit(t, writer, "a.txt", map[string]string{"content": "a2", "branch": "feature", "sourceCommitId": head.ID.String()}, false, http.StatusOK)
		assert.Equal(t, "a2", content("feature", "a.txt"))

		// a file deleted since sourceCommitId is a conflict, never created again
		edit(t, writer, "gone.txt", map[string]string{"content": "g", "branch": "feature"}, false, http.StatusOK)
		before, err := gitRepo.GetBranchCommitID("feature")
		require.NoError(t, err)
		_, err = files_service.ChangeRepoFiles(ctx, repo3, admin, &files_service.ChangeRepoFilesOptions{
			Files: []*files_service.ChangeRepoFile{{Operation: "delete", TreePath: "gone.txt"}}, OldBranch: "feature", LastCommitID: before,
		})
		require.NoError(t, err)
		message, _ = errorOf(t, edit(t, writer, "gone.txt", map[string]string{"content": "g2", "branch": "feature", "sourceCommitId": before}, false, http.StatusConflict))
		assert.Contains(t, message, "deleted")
		commit, err := gitRepo.GetBranchCommit("feature")
		require.NoError(t, err)
		_, err = commit.GetTreeEntryByPath("gone.txt")
		require.Error(t, err, "not created again")

		// content above [repository.upload] FILE_MAX_SIZE is refused before the body is read in full
		func() {
			defer test.MockVariableValue(&setting.Repository.Upload.FileMaxSize, 1)()
			_, exception = errorOf(t, edit(t, writer, "big.txt", map[string]string{"content": strings.Repeat("x", 3<<20), "branch": "feature"}, false, http.StatusRequestEntityTooLarge))
			assert.Equal(t, "com.atlassian.bitbucket.validation.ArgumentValidationException", exception)
			errorOf(t, edit(t, writer, "big.txt", map[string]string{"content": strings.Repeat("x", 3<<19), "branch": "feature"}, false, http.StatusRequestEntityTooLarge))
			// the body limit itself: small content, an oversize other field
			errorOf(t, edit(t, writer, "big.txt", map[string]string{"content": "x", "message": strings.Repeat("m", 3<<20), "branch": "feature"}, false, http.StatusRequestEntityTooLarge))
		}()
		commit, err = gitRepo.GetBranchCommit("feature")
		require.NoError(t, err)
		_, err = commit.GetTreeEntryByPath("big.txt")
		require.Error(t, err, "nothing committed")

		// a new branch name is checked as the branch create checks it
		invalid := []string{"bad..name", "-dash", "HEAD", "refs/x", strings.Repeat("b", 101)}
		for _, name := range invalid {
			errorOf(t, edit(t, writer, "c.txt", map[string]string{"content": "c", "branch": name, "sourceBranch": "feature"}, false, http.StatusBadRequest))
			assert.False(t, gitRepo.IsBranchExist(name), name)
		}
		// also the first branch of an empty repository
		site := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{OwnerID: 3, LowerName: "site"})
		require.True(t, site.IsEmpty)
		for _, name := range invalid {
			body := &bytes.Buffer{}
			mw := multipart.NewWriter(body)
			require.NoError(t, mw.WriteField("content", "readme"))
			require.NoError(t, mw.WriteField("branch", name))
			require.NoError(t, mw.Close())
			req := NewRequestWithBody(t, "PUT", "/rest/api/1.0/projects/PLAT/repos/site/browse/README.md", body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			MakeRequest(t, req.AddTokenAuth(writer), http.StatusBadRequest)
		}
		assert.True(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: site.ID}).IsEmpty, "no branch was created")

		// sourceBranch creates the branch
		edit(t, writer, "c.txt", map[string]string{"content": "c", "branch": "edits", "sourceBranch": "feature"}, false, http.StatusOK)
		assert.Equal(t, "c", content("edits", "c.txt"))
		edit(t, writer, "d.txt", map[string]string{"content": "d", "branch": "edits", "sourceBranch": "feature"}, false, http.StatusConflict)
		_, exception = errorOf(t, edit(t, writer, "c.txt", map[string]string{"content": "c", "branch": "nope"}, false, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.repository.NoSuchBranchException", exception)
		_, exception = errorOf(t, edit(t, writer, "e.txt", map[string]string{"content": "e", "branch": "feature", "sourceCommitId": "0000000000000000000000000000000000000000"}, false, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.commit.NoSuchCommitException", exception)
		errorOf(t, edit(t, writer, "e.txt", map[string]string{"content": "e"}, false, http.StatusBadRequest))
		errorOf(t, edit(t, writer, "e.txt", map[string]string{"branch": "feature"}, false, http.StatusBadRequest))
		errorOf(t, edit(t, writer, ".git/config", map[string]string{"content": "x", "branch": "feature"}, false, http.StatusBadRequest))
		errorOf(t, send(t, "PUT", writer, browse+"e.txt", map[string]any{"content": "e", "branch": "feature"}, http.StatusBadRequest))

		// a protected branch refuses the commit, on the branch and as a new branch
		require.NoError(t, git_model.UpdateProtectBranch(ctx, repo3, &git_model.ProtectedBranch{RepoID: repo3.ID, RuleName: "edits*"}, git_model.WhitelistOptions{}))
		edits, err := gitRepo.GetBranchCommitID("edits")
		require.NoError(t, err)
		message, exception = errorOf(t, edit(t, writer, "c.txt", map[string]string{"content": "c2", "branch": "edits", "sourceCommitId": edits}, false, http.StatusForbidden))
		assert.Equal(t, "com.atlassian.bitbucket.AuthorisationException", exception)
		assert.Contains(t, message, "edits")
		message, _ = errorOf(t, edit(t, writer, "c.txt", map[string]string{"content": "c", "branch": "edits2", "sourceBranch": "feature"}, false, http.StatusForbidden))
		assert.Contains(t, message, "protected")
		assert.Equal(t, "c", content("edits", "c.txt"))
		assert.False(t, gitRepo.IsBranchExist("edits2"))
		require.NoError(t, git_model.DeleteProtectedBranch(ctx, repo3, unittest.AssertExistsAndLoadBean(t, &git_model.ProtectedBranch{RepoID: repo3.ID, RuleName: "edits*"}).ID, false))

		// writes need write access, the write scope and an access token
		edit(t, owner, "e.txt", map[string]string{"content": "e", "branch": "feature"}, false, http.StatusForbidden)
		otherWriter := getUserToken(t, "user5", auth_model.AccessTokenScopeWriteRepository)
		edit(t, otherWriter, "e.txt", map[string]string{"content": "e", "branch": "feature"}, false, http.StatusNotFound)
		sendPassword(t, "PUT", browse+"e.txt", nil)
		send(t, "DELETE", writer, "/rest/branch-utils/1.0/projects/PLAT/repos/repo3/branches", map[string]any{"name": "edits"}, http.StatusNoContent)
	})

	t.Run("default branch", func(t *testing.T) {
		repository := "/rest/api/1.0/projects/PLAT/repos/repo3"
		send(t, "PUT", writer, repository+"/default-branch", map[string]any{"id": "refs/heads/master"}, http.StatusNoContent)
		assert.Equal(t, "master", get(t, owner, repository+"/default-branch", http.StatusOK)["displayId"])
		assert.Equal(t, "master", unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo3.ID}).DefaultBranch)
		_, exception := errorOf(t, send(t, "PUT", writer, repository+"/default-branch", map[string]any{"id": "refs/heads/nope"}, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.repository.NoSuchBranchException", exception)
		errorOf(t, send(t, "PUT", writer, repository+"/default-branch", map[string]any{"id": "bad..name"}, http.StatusBadRequest))
		// the older path
		send(t, "PUT", writer, repository+"/branches/default", map[string]any{"id": "feature"}, http.StatusNoContent)
		assert.Equal(t, "feature", get(t, owner, repository+"/branches/default", http.StatusOK)["displayId"])

		// repository admin, the write scope and an access token
		send(t, "PUT", owner, repository+"/default-branch", map[string]any{"id": "master"}, http.StatusForbidden)
		send(t, "PUT", getUserToken(t, "user5", auth_model.AccessTokenScopeWriteRepository), repository+"/default-branch", map[string]any{"id": "master"}, http.StatusNotFound)
		sendPassword(t, "PUT", repository+"/default-branch", map[string]any{"id": "master"})
		send(t, "PUT", writer, repository+"/permissions/users?name=user4&permission=REPO_WRITE", nil, http.StatusNoContent)
		defer send(t, "DELETE", writer, repository+"/permissions/users?name=user4", nil, http.StatusNoContent)
		send(t, "PUT", getUserToken(t, "user4", auth_model.AccessTokenScopeWriteRepository), repository+"/default-branch", map[string]any{"id": "master"}, http.StatusForbidden)
		assert.Equal(t, "feature", unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo3.ID}).DefaultBranch)
	})

	t.Run("tag writes", func(t *testing.T) {
		tags := "/rest/git/1.0/projects/PLAT/repos/repo3/tags"
		// annotated with a message, lightweight without
		v := send(t, "POST", writer, tags, map[string]any{"name": "v3.0", "startPoint": head.ID.String(), "message": "the third release"}, http.StatusOK)
		bitbucketShape(t, "tag", bitbucketExample(t, "tag"), v)
		assert.Equal(t, "refs/tags/v3.0", v["id"])
		assert.Equal(t, head.ID.String(), v["latestCommit"])
		assert.NotEmpty(t, v["hash"])
		v = send(t, "POST", writer, "/rest/git/latest/projects/PLAT/repos/repo3/tags", map[string]any{"name": "v3.1"}, http.StatusOK)
		assert.Nil(t, v["hash"])
		assert.Equal(t, "v3.1", get(t, owner, "/rest/api/1.0/projects/PLAT/repos/repo3/tags/v3.1", http.StatusOK)["displayId"])
		errorOf(t, send(t, "POST", writer, tags, map[string]any{"name": "v3.0"}, http.StatusConflict))
		errorOf(t, send(t, "POST", writer, tags, map[string]any{"name": "bad..tag"}, http.StatusBadRequest))
		_, exception := errorOf(t, send(t, "POST", writer, tags, map[string]any{"name": "v4", "startPoint": "nope"}, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.commit.NoSuchCommitException", exception)

		// a start point must be on a branch or a tag
		elsewhere, _, err := git.NewCommand(ctx, "commit-tree", "-m", "on no branch").AddDynamicArguments(head.ID.String() + "^{tree}").
			RunStdString(&git.RunOpts{Dir: repo3.RepoPath(), Env: append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")})
		require.NoError(t, err)
		elsewhere = strings.TrimSpace(elsewhere)
		require.NoError(t, git.NewCommand(ctx, "update-ref", "refs/pull/99/head").AddDynamicArguments(elsewhere).Run(&git.RunOpts{Dir: repo3.RepoPath()}))
		errorOf(t, send(t, "POST", writer, tags, map[string]any{"name": "v5", "startPoint": elsewhere}, http.StatusBadRequest))
		get(t, owner, "/rest/api/1.0/projects/PLAT/repos/repo3/tags/v5", http.StatusNotFound)
		// a tag named like the start point doesn't make it one: the name is read as the commit or the other ref first
		for _, tag := range []string{elsewhere, "pull/99/head"} {
			require.NoError(t, git.NewCommand(ctx, "update-ref").AddDynamicArguments(git.TagPrefix+tag, head.ID.String()).Run(&git.RunOpts{Dir: repo3.RepoPath()}))
			errorOf(t, send(t, "POST", writer, tags, map[string]any{"name": "v5", "startPoint": tag}, http.StatusBadRequest))
			require.NoError(t, git.NewCommand(ctx, "update-ref", "-d").AddDynamicArguments(git.TagPrefix+tag).Run(&git.RunOpts{Dir: repo3.RepoPath()}))
		}
		get(t, owner, "/rest/api/1.0/projects/PLAT/repos/repo3/tags/v5", http.StatusNotFound)

		t.Run("creating a tag is heavy work", func(t *testing.T) {
			mockRateLimit(t, map[string]setting.RateLimitClass{
				ratelimit.Heavy: {AuthenticatedRate: slow, AuthenticatedBurst: 1, AnonymousRate: slow, AnonymousBurst: 1},
			}, "")
			send(t, "POST", writer, tags, map[string]any{"name": "heavy-1"}, http.StatusOK)
			send(t, "POST", writer, tags, map[string]any{"name": "heavy-2"}, http.StatusTooManyRequests)
		})

		// protected tags refuse create and delete
		send(t, "POST", writer, tags, map[string]any{"name": "locked-1"}, http.StatusOK)
		require.NoError(t, git_model.InsertProtectedTag(ctx, &git_model.ProtectedTag{RepoID: repo3.ID, NamePattern: "locked-*"}))
		message, exception := errorOf(t, send(t, "POST", writer, tags, map[string]any{"name": "locked-2"}, http.StatusForbidden))
		assert.Contains(t, message, "protected")
		assert.Equal(t, "com.atlassian.bitbucket.AuthorisationException", exception)
		message, _ = errorOf(t, send(t, "DELETE", writer, tags+"/locked-1", nil, http.StatusForbidden))
		assert.Contains(t, message, "protected")
		assert.True(t, gitRepo.IsTagExist("locked-1"))
		assert.False(t, gitRepo.IsTagExist("locked-2"))

		// writes need write access, the write scope and an access token
		send(t, "POST", owner, tags, map[string]any{"name": "x"}, http.StatusForbidden)
		otherWriter := getUserToken(t, "user5", auth_model.AccessTokenScopeWriteRepository)
		send(t, "POST", otherWriter, tags, map[string]any{"name": "x"}, http.StatusNotFound)
		send(t, "DELETE", otherWriter, tags+"/v3.0", nil, http.StatusNotFound)
		sendPassword(t, "POST", tags, map[string]any{"name": "x"})
		sendPassword(t, "DELETE", tags+"/v3.0", nil)

		send(t, "DELETE", writer, tags+"/v3.0", nil, http.StatusNoContent)
		assert.False(t, gitRepo.IsTagExist("v3.0"))
		_, exception = errorOf(t, send(t, "DELETE", writer, tags+"/v3.0", nil, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.repository.NoSuchTagException", exception)
		send(t, "DELETE", writer, tags+"/v3.1", nil, http.StatusNoContent)
	})

	t.Run("webhooks", func(t *testing.T) {
		hooks := "/rest/api/1.0/projects/PLAT/repos/repo3/webhooks"
		// the fixtures' webhook 3, on events no Bitbucket event maps to
		assert.Equal(t, []any{float64(3)}, field(page(t, get(t, owner, hooks, http.StatusOK), "webhook", "secret"), "id"))
		create := map[string]any{
			"name": "ci", "url": "https://ci.example.com/hook", "events": []string{"repo:refs_changed", "pr:opened"},
			"configuration": map[string]any{"secret": "a-webhook-secret"}, "credentials": map[string]any{"username": "ci", "password": "a-ci-password"},
		}
		v := send(t, "POST", writer, hooks, create, http.StatusCreated)
		bitbucketShape(t, "webhook", bitbucketExample(t, "webhook"), v, "secret")
		assert.Equal(t, "ci", v["name"])
		assert.Equal(t, true, v["active"])
		assert.Equal(t, "repository", v["scopeType"])
		assert.Equal(t, []any{"repo:refs_changed", "pr:opened", "pr:modified", "pr:to_ref_updated", "pr:merged", "pr:declined"}, v["events"])
		assert.Empty(t, v["configuration"], "the secret is never answered")
		id := int64(v["id"].(float64))
		w := unittest.AssertExistsAndLoadBean(t, &webhook_model.Webhook{ID: id, RepoID: repo3.ID})
		assert.Equal(t, "a-webhook-secret", w.Secret)
		assert.Equal(t, webhook_module.FORGEJO, w.Type)
		assert.True(t, w.HasPushEvent() && w.HasCreateEvent() && w.HasDeleteEvent() && w.HasPullRequestEvent())
		assert.False(t, w.HasIssuesEvent())
		authorization, err := w.HeaderAuthorization()
		require.NoError(t, err)
		assert.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte("ci:a-ci-password")), authorization)

		one := fmt.Sprintf("%s/%d", hooks, id)
		got := get(t, owner, one, http.StatusOK)
		assert.Equal(t, v["events"], got["events"])
		assert.NotContains(t, MakeRequest(t, NewRequest(t, "GET", hooks).AddTokenAuth(owner), http.StatusOK).Body.String(), "a-webhook-secret")
		assert.Equal(t, []any{float64(3), float64(id)}, field(page(t, get(t, owner, hooks, http.StatusOK), "webhook", "secret"), "id"))
		v = get(t, owner, hooks+"?start=1&limit=1", http.StatusOK)
		assert.Equal(t, []any{float64(id)}, field(page(t, v, "webhook", "secret"), "id"))
		assert.Equal(t, true, v["isLastPage"])
		// a huge start is an empty last page
		v = get(t, owner, hooks+"?start=99999999999&limit=5000", http.StatusOK)
		assert.Empty(t, page(t, v, "webhook", "secret"))
		assert.Equal(t, true, v["isLastPage"])
		assert.EqualValues(t, 1000, v["limit"])

		// an update changes what it names; events replace the events
		v = send(t, "PUT", writer, one, map[string]any{"name": "ci-2", "events": []string{"pr:comment:added"}, "active": false}, http.StatusOK)
		assert.Equal(t, "ci-2", v["name"])
		assert.Equal(t, false, v["active"])
		assert.Equal(t, []any{"pr:comment:added", "pr:comment:edited", "pr:comment:deleted"}, v["events"])
		assert.Equal(t, "https://ci.example.com/hook", v["url"])
		w = unittest.AssertExistsAndLoadBean(t, &webhook_model.Webhook{ID: id})
		assert.Equal(t, "a-webhook-secret", w.Secret, "kept when the configuration is left out")
		assert.False(t, w.HasPushEvent())
		// an update keeps the branch filter set in gitdepo
		w = unittest.AssertExistsAndLoadBean(t, &webhook_model.Webhook{ID: id})
		w.BranchFilter = "release/*"
		require.NoError(t, w.UpdateEvent())
		require.NoError(t, webhook_model.UpdateWebhook(ctx, w, false, false))
		send(t, "PUT", writer, one, map[string]any{"events": []string{"repo:refs_changed"}}, http.StatusOK)
		w = unittest.AssertExistsAndLoadBean(t, &webhook_model.Webhook{ID: id})
		assert.Equal(t, "release/*", w.BranchFilter)
		assert.True(t, w.HasPushEvent())
		send(t, "PUT", writer, one, map[string]any{"configuration": map[string]any{"secret": ""}, "credentials": map[string]any{}}, http.StatusOK)
		w = unittest.AssertExistsAndLoadBean(t, &webhook_model.Webhook{ID: id})
		assert.Empty(t, w.Secret)
		assert.Empty(t, w.HeaderAuthorizationEncrypted)

		// events gitdepo has no native event for, and unknown ones, are refused
		message, exception := errorOf(t, send(t, "POST", writer, hooks, map[string]any{"name": "x", "url": "https://ci.example.com/x", "events": []string{"repo:modified"}}, http.StatusBadRequest))
		assert.Contains(t, message, "not supported by gitdepo")
		assert.Equal(t, "com.atlassian.bitbucket.validation.ArgumentValidationException", exception)
		message, _ = errorOf(t, send(t, "PUT", writer, one, map[string]any{"events": []string{"repo:nope"}}, http.StatusBadRequest))
		assert.Contains(t, message, "repo:nope")
		errorOf(t, send(t, "POST", writer, hooks, map[string]any{"name": "x", "url": "ftp://ci.example.com/x", "events": []string{"repo:forked"}}, http.StatusBadRequest))
		errorOf(t, send(t, "POST", writer, hooks, map[string]any{"name": "x", "url": "https://ci.example.com/x", "events": []string{}}, http.StatusBadRequest))
		errorOf(t, send(t, "POST", writer, hooks, map[string]any{"url": "https://ci.example.com/x", "events": []string{"repo:forked"}}, http.StatusBadRequest))
		assert.Equal(t, "ci-2", unittest.AssertExistsAndLoadBean(t, &webhook_model.Webhook{ID: id}).Name)

		// repository admin only, the write scope for writes and an access token
		repository := "/rest/api/1.0/projects/PLAT/repos/repo3"
		send(t, "PUT", writer, repository+"/permissions/users?name=user4&permission=REPO_WRITE", nil, http.StatusNoContent)
		defer send(t, "DELETE", writer, repository+"/permissions/users?name=user4", nil, http.StatusNoContent)
		repoWriter := getUserToken(t, "user4", auth_model.AccessTokenScopeWriteRepository)
		get(t, repoWriter, hooks, http.StatusForbidden)
		get(t, repoWriter, one, http.StatusForbidden)
		send(t, "DELETE", repoWriter, one, nil, http.StatusForbidden)
		send(t, "POST", owner, hooks, create, http.StatusForbidden)
		_, exception = errorOf(t, get(t, other, one, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.repository.NoSuchRepositoryException", exception)
		sendPassword(t, "POST", hooks, create)
		sendPassword(t, "DELETE", one, nil)
		// a webhook of another repository is not found here
		otherHook := &webhook_model.Webhook{RepoID: 1, URL: "https://ci.example.com/other", HTTPMethod: "POST", ContentType: webhook_model.ContentTypeJSON, Type: webhook_module.FORGEJO, HookEvent: &webhook_module.HookEvent{PushOnly: true}}
		require.NoError(t, otherHook.UpdateEvent())
		require.NoError(t, webhook_model.CreateWebhook(ctx, otherHook, ""))
		_, exception = errorOf(t, get(t, owner, fmt.Sprintf("%s/%d", hooks, otherHook.ID), http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.webhook.NoSuchWebhookException", exception)
		send(t, "DELETE", writer, fmt.Sprintf("%s/%d", hooks, otherHook.ID), nil, http.StatusNotFound)
		unittest.AssertExistsAndLoadBean(t, &webhook_model.Webhook{ID: otherHook.ID})

		send(t, "DELETE", writer, one, nil, http.StatusNoContent)
		unittest.AssertNotExistsBean(t, &webhook_model.Webhook{ID: id})
		_, exception = errorOf(t, send(t, "DELETE", writer, one, nil, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.webhook.NoSuchWebhookException", exception)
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

	t.Run("branch rules", func(t *testing.T) {
		sendAny := func(t *testing.T, method, token, path string, body any, status int) any {
			t.Helper()
			req := NewRequestWithJSON(t, method, path, body)
			if token != "" {
				req.AddTokenAuth(token)
			}
			resp := MakeRequest(t, req, status)
			if resp.Body.Len() == 0 {
				return nil
			}
			var v any
			require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &v), resp.Body.String())
			return v
		}
		branch := func(name string) map[string]any {
			return map[string]any{"id": "refs/heads/" + name, "type": map[string]any{"id": "BRANCH"}}
		}
		pattern := func(id string) map[string]any {
			return map[string]any{"id": id, "type": map[string]any{"id": "PATTERN"}}
		}
		anyRef := map[string]any{"id": "ANY_REF_MATCHER_ID", "type": map[string]any{"id": "ANY_REF"}}
		admin := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository)
		otherWriter := getUserToken(t, "user5", auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository)
		// a collaborator who writes the code but doesn't administer the repository
		user10 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 10})
		require.NoError(t, repo_module.AddCollaborator(ctx, repo3, user10, perm.AccessModeWrite))
		collaborator := getUserToken(t, "user10", auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository)
		rule := func(t *testing.T, repoID int64, name string) *git_model.ProtectedBranch {
			t.Helper()
			r, err := git_model.GetProtectedBranchRuleByName(ctx, repoID, name)
			require.NoError(t, err)
			return r
		}
		types := func(values []map[string]any) []string {
			out := []string{}
			for _, v := range values {
				out = append(out, v["matcher"].(map[string]any)["displayId"].(string)+" "+v["type"].(string))
			}
			return out
		}

		t.Run("restrictions", func(t *testing.T) {
			path := "/rest/branch-permissions/2.0/projects/PLAT/repos/repo3/restrictions"
			v := send(t, "POST", writer, path, map[string]any{"type": "read-only", "matcher": branch("release"), "users": []string{"user2"}}, http.StatusOK)
			bitbucketShape(t, "restriction", bitbucketExample(t, "restriction"), v, "emailAddress")
			assert.Equal(t, "read-only", v["type"])
			assert.Equal(t, map[string]any{"resourceId": float64(repo3.ID), "type": "REPOSITORY"}, v["scope"])
			assert.Equal(t, "refs/heads/release", v["matcher"].(map[string]any)["id"])
			assert.Equal(t, []any{"user2"}, field(toMaps(v["users"]), "name"))
			release := rule(t, repo3.ID, "release")
			assert.EqualValues(t, release.ID*10+1, v["id"])
			assert.True(t, release.EnableMergeWhitelist && release.EnableWhitelist && release.CanPush)
			assert.Equal(t, []int64{2}, release.WhitelistUserIDs)
			assert.Equal(t, []int64{2}, release.MergeWhitelistUserIDs)

			// several at once, as application/vnd.atl.bitbucket.bulk+json sends them; userSlugs is the other form
			list := sendAny(t, "POST", writer, path, []map[string]any{
				{"type": "no-deletes", "matcher": branch("release"), "userSlugs": []string{"user2"}},
				{"type": "pull-request-only", "matcher": pattern("refs/heads/hotfix/*")},
			}, http.StatusOK)
			assert.Equal(t, []string{"release no-deletes", "refs/heads/hotfix/* pull-request-only"}, types(toMaps(list)))
			assert.Equal(t, []int64{2}, rule(t, repo3.ID, "release").DeleteAllowlistUserIDs)
			hotfix := rule(t, repo3.ID, "hotfix/*")
			assert.False(t, hotfix.CanPush, "nobody pushes without exemptions")

			values := page(t, get(t, writer, path, http.StatusOK), "restriction", "emailAddress")
			assert.ElementsMatch(t, []string{
				"release read-only", "release no-deletes", "release fast-forward-only",
				"refs/heads/hotfix/* pull-request-only", "refs/heads/hotfix/* no-deletes", "refs/heads/hotfix/* fast-forward-only",
			}, types(values))
			assert.Equal(t, []string{"release no-deletes"}, types(page(t, get(t, writer, path+"?type=no-deletes&matcherType=BRANCH&matcherId=refs/heads/release", http.StatusOK), "restriction", "emailAddress")))
			v = get(t, writer, path+"?limit=2", http.StatusOK)
			assert.Len(t, page(t, v, "restriction", "emailAddress"), 2)
			assert.Equal(t, false, v["isLastPage"])
			assert.EqualValues(t, 2, v["nextPageStart"])
			v = get(t, writer, path+"?start=9999999999999&limit=5", http.StatusOK)
			assert.Empty(t, page(t, v, "restriction"))
			assert.Equal(t, true, v["isLastPage"])
			id := fmt.Sprint(release.ID*10 + 2)
			assert.Equal(t, "no-deletes", get(t, writer, path+"/"+id, http.StatusOK)["type"])
			_, exception := errorOf(t, get(t, writer, path+"/999999993", http.StatusNotFound))
			assert.Equal(t, "com.atlassian.bitbucket.NoSuchEntityException", exception)

			// what gitdepo can't stand for answers 400
			for _, bad := range []map[string]any{
				{"type": "no-creates", "matcher": branch("release")},
				{"type": "read-only", "matcher": pattern("release/*")}, // Bitbucket matches tags too
				{"type": "read-only", "matcher": map[string]any{"id": "production", "type": map[string]any{"id": "MODEL_BRANCH"}}},
				{"type": "read-only", "matcher": anyRef},
				{"type": "read-only", "matcher": branch("release"), "users": []string{"user5"}},     // can't write the code
				{"type": "read-only", "matcher": branch("release"), "users": []string{"nobody"}},    // no such user
				{"type": "read-only", "matcher": branch("release"), "groups": []string{"nobody"}},   // no such team
				{"type": "no-deletes", "matcher": branch("release"), "accessKeyIds": []int{999999}}, // no deploy key of the repository
				{"type": "read-only"},
			} {
				errorOf(t, send(t, "POST", writer, path, bad, http.StatusBadRequest))
			}
			// a bulk request is checked whole before anything is written
			errorOf(t, send(t, "POST", writer, path, []map[string]any{
				{"type": "no-deletes", "matcher": branch("staging")},
				{"type": "no-deletes", "matcher": pattern("staging")},
			}, http.StatusBadRequest))
			assert.Nil(t, rule(t, repo3.ID, "staging"))
			// also against the state the earlier ones leave: read-only, then pull-request-only on the same branch
			errorOf(t, send(t, "POST", writer, path, []map[string]any{
				{"type": "no-deletes", "matcher": branch("staging")},
				{"type": "read-only", "matcher": branch("bulk")},
				{"type": "pull-request-only", "matcher": branch("bulk")},
			}, http.StatusConflict))
			assert.Nil(t, rule(t, repo3.ID, "staging"))
			assert.Nil(t, rule(t, repo3.ID, "bulk"))
			// a user the caller can't see is missing, like one that doesn't exist
			message, _ := errorOf(t, send(t, "POST", writer, path, map[string]any{"type": "no-deletes", "matcher": branch("staging"), "users": []string{"user31"}}, http.StatusBadRequest))
			assert.Equal(t, "No such user 'user31'.", message)
			// read-only includes pull-request-only
			errorOf(t, send(t, "POST", writer, path, map[string]any{"type": "pull-request-only", "matcher": branch("release")}, http.StatusConflict))
			// deletion and force pushes are blocked by every rule: they go only with the rule
			errorOf(t, send(t, "DELETE", writer, path+"/"+id, nil, http.StatusConflict))
			send(t, "DELETE", writer, path+"/"+fmt.Sprint(release.ID*10+1), nil, http.StatusNoContent)
			release = rule(t, repo3.ID, "release")
			assert.True(t, release.CanPush)
			assert.False(t, release.EnableWhitelist || release.EnableMergeWhitelist)
			send(t, "DELETE", writer, path+"/"+fmt.Sprint(release.ID*10+3), nil, http.StatusNoContent)
			assert.Nil(t, rule(t, repo3.ID, "release"))
			send(t, "GET", writer, path+"/"+id, nil, http.StatusNotFound)
			// a rule with other settings stays: its no-deletes can't be deleted here
			send(t, "DELETE", writer, path+"/"+fmt.Sprint(hotfix.ID*10+4), nil, http.StatusNoContent)
			hotfix = rule(t, repo3.ID, "hotfix/*")
			hotfix.EnableStatusCheck, hotfix.StatusCheckContexts = true, []string{"ci"}
			require.NoError(t, git_model.UpdateProtectBranch(ctx, repo3, hotfix, git_model.WhitelistOptions{}))
			errorOf(t, send(t, "DELETE", writer, path+"/"+fmt.Sprint(hotfix.ID*10+2), nil, http.StatusConflict))
			require.NoError(t, git_model.DeleteProtectedBranch(ctx, repo3, hotfix.ID, false))

			// repository admins, with an access token and the write scope
			send(t, "GET", other, path, nil, http.StatusNotFound)
			send(t, "POST", otherWriter, path, map[string]any{"type": "no-deletes", "matcher": branch("x")}, http.StatusNotFound)
			send(t, "GET", collaborator, path, nil, http.StatusForbidden)
			send(t, "POST", collaborator, path, map[string]any{"type": "no-deletes", "matcher": branch("x")}, http.StatusForbidden)
			send(t, "POST", owner, path, map[string]any{"type": "no-deletes", "matcher": branch("x")}, http.StatusForbidden)
			sendPassword(t, "POST", path, map[string]any{"type": "no-deletes", "matcher": branch("x")})
			assert.Nil(t, rule(t, repo3.ID, "x"))
		})

		t.Run("overlapping rules", func(t *testing.T) {
			// gitdepo applies only the first matching rule of a level, so a write never makes a rule that shares
			// branches with another one: it names the existing rule by its matcher, or answers 409
			path := "/rest/branch-permissions/2.0/projects/PLAT/repos/repo3/restrictions"
			builds := "/rest/required-builds/latest/projects/PLAT/repos/repo3/condition"
			reviewers := "/rest/default-reviewers/1.0/projects/PLAT/repos/repo3/condition"
			send(t, "POST", writer, path, map[string]any{"type": "pull-request-only", "matcher": pattern("refs/heads/rel/*")}, http.StatusOK)
			rel := rule(t, repo3.ID, "rel/*")
			message, _ := errorOf(t, send(t, "POST", writer, builds, map[string]any{"buildParentKeys": []string{"ci"}, "refMatcher": branch("rel/1.0")}, http.StatusConflict))
			assert.Contains(t, message, `"rel/*"`)
			errorOf(t, send(t, "POST", writer, reviewers, map[string]any{"targetMatcher": branch("rel/1.0"), "reviewers": []map[string]any{{"name": "user2"}}, "requiredApprovals": 1}, http.StatusConflict))
			errorOf(t, send(t, "POST", writer, path, map[string]any{"type": "no-deletes", "matcher": branch("REL/1.0")}, http.StatusConflict))
			errorOf(t, send(t, "POST", writer, path, map[string]any{"type": "no-deletes", "matcher": pattern("refs/heads/rel/1.*")}, http.StatusConflict))
			assert.Nil(t, rule(t, repo3.ID, "rel/1.0"))
			assert.False(t, rule(t, repo3.ID, "rel/*").CanPush, "the pattern rule still refuses direct pushes")
			// the pattern's own matcher names its rule
			v := send(t, "POST", writer, builds, map[string]any{"buildParentKeys": []string{"ci"}, "refMatcher": pattern("refs/heads/rel/*")}, http.StatusOK)
			assert.EqualValues(t, rel.ID, v["id"])

			// a pattern over a branch with its own rule, and a pattern that reads back in another form
			send(t, "POST", writer, path, map[string]any{"type": "no-deletes", "matcher": branch("solo")}, http.StatusOK)
			errorOf(t, send(t, "POST", writer, path, map[string]any{"type": "pull-request-only", "matcher": pattern("refs/heads/sol*")}, http.StatusConflict))
			send(t, "POST", writer, path, map[string]any{"type": "no-deletes", "matcher": pattern("refs/heads/rc/**")}, http.StatusOK)
			rc := rule(t, repo3.ID, "rc{,/**}")
			v = send(t, "POST", writer, builds, map[string]any{"buildParentKeys": []string{"ci"}, "refMatcher": pattern("refs/heads/rc/**")}, http.StatusOK)
			assert.EqualValues(t, rc.ID, v["id"])
			v = send(t, "POST", writer, path, map[string]any{"type": "pull-request-only", "matcher": pattern("refs/heads/rc/**")}, http.StatusOK)
			assert.EqualValues(t, rc.ID*10+4, v["id"])
			// a rule made in gitdepo is found by the matcher it reads back as, not by its name: rc/** reads back as
			// refs/heads/rc/** although the request's pattern translates to rc{,/**}
			require.NoError(t, git_model.DeleteProtectedBranch(ctx, repo3, rc.ID, false))
			native := &git_model.ProtectedBranch{RepoID: repo3.ID, RuleName: "rc/**", CanPush: true}
			require.NoError(t, git_model.UpdateProtectBranch(ctx, repo3, native, git_model.WhitelistOptions{}))
			v = send(t, "POST", writer, builds, map[string]any{"buildParentKeys": []string{"ci"}, "refMatcher": pattern("refs/heads/rc/**")}, http.StatusOK)
			assert.EqualValues(t, native.ID, v["id"])
			assert.Nil(t, rule(t, repo3.ID, "rc{,/**}"))
			assert.True(t, rule(t, repo3.ID, "rc/**").EnableStatusCheck)

			// a move onto an overlapping branch is refused and leaves the condition where it was
			v = send(t, "POST", writer, builds, map[string]any{"buildParentKeys": []string{"ci"}, "refMatcher": branch("mv")}, http.StatusOK)
			mv := fmt.Sprint(v["id"])
			errorOf(t, send(t, "PUT", writer, builds+"/"+mv, map[string]any{"buildParentKeys": []string{"ci"}, "refMatcher": pattern("refs/heads/rel/**")}, http.StatusConflict))
			assert.True(t, rule(t, repo3.ID, "mv").EnableStatusCheck)
			assert.Nil(t, rule(t, repo3.ID, "rel{,/**}"))
			v = send(t, "POST", writer, reviewers, map[string]any{"targetMatcher": branch("mv"), "reviewers": []map[string]any{{"name": "user2"}}, "requiredApprovals": 1}, http.StatusOK)
			condition := int64(v["id"].(float64))
			errorOf(t, send(t, "PUT", writer, reviewers+"/"+fmt.Sprint(condition), map[string]any{"targetMatcher": branch("rel/2"), "reviewers": []map[string]any{{"name": "user2"}}, "requiredApprovals": 1}, http.StatusConflict))
			unittest.AssertExistsAndLoadBean(t, &git_model.ApprovalRule{ID: condition})
			assert.Nil(t, rule(t, repo3.ID, "rel/2"))

			for _, name := range []string{"rel/*", "solo", "rc/**", "mv"} {
				require.NoError(t, git_model.DeleteProtectedBranch(ctx, repo3, rule(t, repo3.ID, name).ID, false))
			}
		})

		t.Run("default branch protection", func(t *testing.T) {
			site := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{OwnerID: 3, LowerName: "site"})
			require.NoError(t, git_model.ProtectDefaultBranch(ctx, site))
			main := rule(t, site.ID, site.DefaultBranch)
			require.True(t, main.DefaultBranchProtection)
			path := "/rest/branch-permissions/latest/projects/PLAT/repos/site/restrictions"
			assert.Equal(t, []string{
				site.DefaultBranch + " pull-request-only", site.DefaultBranch + " no-deletes", site.DefaultBranch + " fast-forward-only",
			}, types(page(t, get(t, writer, path, http.StatusOK), "restriction")))

			// user2 owns the organization but may not relax the protection: neither lift a restriction nor add exemptions
			_, exception := errorOf(t, send(t, "DELETE", writer, path+"/"+fmt.Sprint(main.ID*10+4), nil, http.StatusForbidden))
			assert.Equal(t, "com.atlassian.bitbucket.AuthorisationException", exception)
			errorOf(t, send(t, "POST", writer, path, map[string]any{"type": "no-deletes", "matcher": branch(site.DefaultBranch), "users": []string{"user2"}}, http.StatusForbidden))
			errorOf(t, send(t, "POST", writer, path, map[string]any{"type": "pull-request-only", "matcher": branch(site.DefaultBranch), "users": []string{"user2"}}, http.StatusForbidden))
			// no-deletes goes only with the rule, after pull-request-only
			errorOf(t, send(t, "DELETE", writer, path+"/"+fmt.Sprint(main.ID*10+2), nil, http.StatusConflict))
			after := rule(t, site.ID, site.DefaultBranch)
			assert.False(t, after.CanPush)
			assert.Empty(t, after.DeleteAllowlistUserIDs)
			// what doesn't relax it is allowed: read-only without exemptions, required builds
			send(t, "POST", writer, path, map[string]any{"type": "read-only", "matcher": branch(site.DefaultBranch)}, http.StatusOK)
			assert.True(t, rule(t, site.ID, site.DefaultBranch).EnableMergeWhitelist)
			build := send(t, "POST", writer, "/rest/required-builds/latest/projects/PLAT/repos/site/condition",
				map[string]any{"buildParentKeys": []string{"ci"}, "refMatcher": branch(site.DefaultBranch)}, http.StatusOK)
			assert.EqualValues(t, main.ID, build["id"])

			// a bulk request that would relax it writes nothing, also not its harmless first item
			errorOf(t, send(t, "POST", writer, path, []map[string]any{
				{"type": "no-deletes", "matcher": branch("staging")},
				{"type": "no-deletes", "matcher": branch(site.DefaultBranch), "users": []string{"user2"}},
			}, http.StatusForbidden))
			assert.Nil(t, rule(t, site.ID, "staging"))
			// deleting read-only lifts only the merge restriction for them: the branch is pull-request-only again
			send(t, "DELETE", writer, path+"/"+fmt.Sprint(main.ID*10+1), nil, http.StatusNoContent)
			after = rule(t, site.ID, site.DefaultBranch)
			assert.False(t, after.EnableMergeWhitelist)
			assert.False(t, after.CanPush)
			assert.Equal(t, []string{
				site.DefaultBranch + " pull-request-only", site.DefaultBranch + " no-deletes", site.DefaultBranch + " fast-forward-only",
			}, types(page(t, get(t, writer, path, http.StatusOK), "restriction")))

			// a site administrator may relax it
			send(t, "POST", writer, path, map[string]any{"type": "read-only", "matcher": branch(site.DefaultBranch)}, http.StatusOK)
			send(t, "DELETE", admin, path+"/"+fmt.Sprint(main.ID*10+1), nil, http.StatusNoContent)
			after = rule(t, site.ID, site.DefaultBranch)
			assert.True(t, after.CanPush)
			assert.True(t, after.DefaultBranchProtection)
		})

		t.Run("project restrictions", func(t *testing.T) {
			path := "/rest/branch-permissions/2.0/projects/PLAT/restrictions"
			v := send(t, "POST", writer, path, map[string]any{"type": "read-only", "matcher": branch("main"), "users": []string{"user2"}}, http.StatusOK)
			bitbucketShape(t, "restriction", bitbucketExample(t, "restriction"), v, "emailAddress")
			assert.Equal(t, map[string]any{"resourceId": float64(plat.ID), "type": "PROJECT"}, v["scope"])
			main, err := git_model.GetOrgProtectedBranchRuleByName(ctx, 3, plat.ID, "main")
			require.NoError(t, err)
			assert.Equal(t, []int64{2}, main.WhitelistUserIDs)
			assert.Len(t, page(t, get(t, writer, path, http.StatusOK), "restriction", "emailAddress"), 3)
			// the repository's list holds only its own rules
			assert.Empty(t, page(t, get(t, writer, "/rest/branch-permissions/2.0/projects/PLAT/repos/repo3/restrictions", http.StatusOK), "restriction"))

			errorOf(t, send(t, "POST", writer, path, map[string]any{"type": "no-deletes", "matcher": branch("main"), "accessKeyIds": []int{1}}, http.StatusBadRequest))
			message, _ := errorOf(t, send(t, "POST", writer, path, map[string]any{"type": "no-deletes", "matcher": branch("main"), "users": []string{"user5"}}, http.StatusBadRequest))
			assert.Equal(t, "User 'user5' is not a member of the organization.", message)
			send(t, "GET", otherWriter, path, nil, http.StatusForbidden)
			send(t, "POST", otherWriter, path, map[string]any{"type": "no-deletes", "matcher": branch("x")}, http.StatusForbidden)
			send(t, "POST", owner, path, map[string]any{"type": "no-deletes", "matcher": branch("x")}, http.StatusForbidden)
			publicOnly := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteOrganization, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopePublicOnly)
			send(t, "GET", publicOnly, path, nil, http.StatusForbidden)

			send(t, "DELETE", writer, path+"/"+fmt.Sprint(main.ID*10+1), nil, http.StatusNoContent)
			send(t, "DELETE", writer, path+"/"+fmt.Sprint(main.ID*10+2), nil, http.StatusNoContent)
			main, err = git_model.GetOrgProtectedBranchRuleByName(ctx, 3, plat.ID, "main")
			require.NoError(t, err)
			assert.Nil(t, main)
		})

		t.Run("default reviewers", func(t *testing.T) {
			repoPath := "/rest/default-reviewers/1.0/projects/PLAT/repos/repo3"
			condition := func(target string, required int, reviewers ...map[string]any) map[string]any {
				return map[string]any{"sourceMatcher": anyRef, "targetMatcher": branch(target), "reviewers": reviewers, "requiredApprovals": required}
			}
			v := send(t, "POST", writer, repoPath+"/condition", condition("feature", 1, map[string]any{"name": "user2"}), http.StatusOK)
			bitbucketShape(t, "reviewer-condition", bitbucketExample(t, "reviewer-condition"), v, "emailAddress")
			first := int64(v["id"].(float64))
			approval := unittest.AssertExistsAndLoadBean(t, &git_model.ApprovalRule{ID: first})
			assert.True(t, approval.RequestReviews)
			assert.Equal(t, []int64{2}, approval.UserIDs)
			assert.EqualValues(t, 1, approval.RequiredCount)
			feature := rule(t, repo3.ID, "feature")
			assert.Equal(t, feature.ID, approval.ProtectedBranchID)
			assert.True(t, feature.CanPush && !feature.EnableWhitelist, "a new rule lets writers push")
			v = send(t, "POST", writer, repoPath+"/condition", map[string]any{
				"sourceMatcher": pattern("refs/heads/topic/*"), "targetMatcher": branch("feature"),
				"reviewers": []map[string]any{{"id": 10}, {"slug": "user2"}}, "requiredApprovals": 2,
			}, http.StatusOK)
			second := int64(v["id"].(float64))
			assert.Equal(t, "refs/heads/topic/*", v["sourceRefMatcher"].(map[string]any)["id"])
			assert.Equal(t, "topic/*", unittest.AssertExistsAndLoadBean(t, &git_model.ApprovalRule{ID: second}).SourceBranchPattern)

			list := toMaps(sendAny(t, "GET", writer, repoPath+"/conditions", nil, http.StatusOK))
			assert.Equal(t, []any{float64(first), float64(second)}, field(list, "id"))
			for _, c := range list {
				bitbucketShape(t, "reviewer-condition", bitbucketExample(t, "reviewer-condition"), c, "emailAddress")
			}
			// an update keeps the IDs of the condition and of the others on the branch
			v = send(t, "PUT", writer, repoPath+"/condition/"+fmt.Sprint(first), condition("feature", 0, map[string]any{"name": "user10"}), http.StatusOK)
			assert.EqualValues(t, first, v["id"])
			assert.EqualValues(t, 0, v["requiredApprovals"])
			unittest.AssertExistsAndLoadBean(t, &git_model.ApprovalRule{ID: second})
			// another target moves it to that branch's rule, with a new ID
			v = send(t, "PUT", writer, repoPath+"/condition/"+fmt.Sprint(first), condition("develop", 1, map[string]any{"name": "user10"}), http.StatusOK)
			moved := int64(v["id"].(float64))
			assert.NotEqual(t, first, moved)
			unittest.AssertNotExistsBean(t, &git_model.ApprovalRule{ID: first})
			assert.Equal(t, rule(t, repo3.ID, "develop").ID, unittest.AssertExistsAndLoadBean(t, &git_model.ApprovalRule{ID: moved}).ProtectedBranchID)

			for _, bad := range []map[string]any{
				condition("feature", 2, map[string]any{"name": "user2"}), // more approvals than reviewers
				condition("feature", 1),
				condition("feature", 1, map[string]any{"name": "user5"}), // can't write the code
				condition("feature", 1, map[string]any{"name": "nobody"}),
				{"targetMatcher": anyRef, "reviewers": []map[string]any{{"name": "user2"}}},
				{"targetMatcher": branch("feature"), "reviewers": []map[string]any{{"name": "user2"}}, "reviewerGroups": []map[string]any{{"name": "devs"}}},
			} {
				errorOf(t, send(t, "POST", writer, repoPath+"/condition", bad, http.StatusBadRequest))
			}
			send(t, "PUT", writer, repoPath+"/condition/999999", condition("feature", 1, map[string]any{"name": "user2"}), http.StatusNotFound)
			send(t, "GET", other, repoPath+"/conditions", nil, http.StatusNotFound)
			send(t, "GET", collaborator, repoPath+"/conditions", nil, http.StatusForbidden)
			send(t, "POST", collaborator, repoPath+"/condition", condition("feature", 1, map[string]any{"name": "user2"}), http.StatusForbidden)
			sendPassword(t, "POST", repoPath+"/condition", condition("feature", 1, map[string]any{"name": "user2"}))

			send(t, "DELETE", writer, repoPath+"/condition/"+fmt.Sprint(second), nil, http.StatusNoContent)
			send(t, "DELETE", writer, repoPath+"/condition/"+fmt.Sprint(moved), nil, http.StatusNoContent)
			assert.Empty(t, sendAny(t, "GET", writer, repoPath+"/conditions", nil, http.StatusOK))
			assert.NotNil(t, rule(t, repo3.ID, "feature"), "the branch's rule stays")

			// a project's conditions are approval rules of its project rules
			v = send(t, "POST", writer, "/rest/default-reviewers/latest/projects/PLAT/condition", condition("main", 1, map[string]any{"name": "user2"}), http.StatusOK)
			assert.Equal(t, map[string]any{"resourceId": float64(plat.ID), "type": "PROJECT"}, v["scope"])
			main, err := git_model.GetOrgProtectedBranchRuleByName(ctx, 3, plat.ID, "main")
			require.NoError(t, err)
			assert.Equal(t, main.ID, unittest.AssertExistsAndLoadBean(t, &git_model.ApprovalRule{ID: int64(v["id"].(float64))}).ProtectedBranchID)
			send(t, "GET", otherWriter, "/rest/default-reviewers/latest/projects/PLAT/conditions", nil, http.StatusForbidden)
			require.NoError(t, git_model.DeleteOrgProtectedBranch(ctx, 3, plat.ID, main.ID))
		})

		t.Run("required builds", func(t *testing.T) {
			path := "/rest/required-builds/latest/projects/PLAT/repos/repo3"
			v := send(t, "POST", writer, path+"/condition", map[string]any{"buildParentKeys": []string{"ci/build", "lint*"}, "refMatcher": branch("feature")}, http.StatusOK)
			bitbucketShape(t, "required-build", bitbucketExample(t, "required-build"), v, "exemptRefMatcher")
			feature := rule(t, repo3.ID, "feature")
			assert.EqualValues(t, feature.ID, v["id"])
			assert.Equal(t, []any{"ci/build", "lint*"}, v["buildParentKeys"])
			// a key is a status context, never a pattern
			assert.Equal(t, []string{"ci/build", `lint\*`}, feature.StatusCheckContexts)
			assert.True(t, feature.EnableStatusCheck)
			errorOf(t, send(t, "POST", writer, path+"/condition", map[string]any{"buildParentKeys": []string{"x"}, "refMatcher": branch("feature")}, http.StatusConflict))
			values := page(t, get(t, writer, path+"/conditions", http.StatusOK), "required-build", "exemptRefMatcher")
			assert.Equal(t, []any{float64(feature.ID)}, field(values, "id"))

			v = send(t, "PUT", writer, path+"/condition/"+fmt.Sprint(feature.ID), map[string]any{"buildParentKeys": []string{"ci/test"}, "refMatcher": branch("feature")}, http.StatusOK)
			assert.Equal(t, []any{"ci/test"}, v["buildParentKeys"])
			v = send(t, "PUT", writer, path+"/condition/"+fmt.Sprint(feature.ID), map[string]any{"buildParentKeys": []string{"ci/test"}, "refMatcher": pattern("refs/heads/release/**")}, http.StatusOK)
			moved := rule(t, repo3.ID, "release{,/**}")
			assert.EqualValues(t, moved.ID, v["id"])
			assert.Equal(t, "refs/heads/release/**", v["refMatcher"].(map[string]any)["id"])
			assert.False(t, rule(t, repo3.ID, "feature").EnableStatusCheck)

			for _, bad := range []map[string]any{
				{"buildParentKeys": []string{}, "refMatcher": branch("main2")},
				{"buildParentKeys": []string{"ci"}, "refMatcher": branch("main2"), "exemptRefMatcher": pattern("refs/heads/hotfix/*")},
				{"buildParentKeys": []string{"ci"}, "refMatcher": branch("main2"), "requiredForPullRequest": false},
				{"buildParentKeys": []string{"ci"}, "refMatcher": anyRef},
			} {
				errorOf(t, send(t, "POST", writer, path+"/condition", bad, http.StatusBadRequest))
			}
			assert.Nil(t, rule(t, repo3.ID, "main2"))
			assert.Empty(t, page(t, get(t, writer, path+"/conditions?start=2147483647&limit=1000", http.StatusOK), "required-build"))
			send(t, "GET", other, path+"/conditions", nil, http.StatusNotFound)
			send(t, "GET", collaborator, path+"/conditions", nil, http.StatusForbidden)
			send(t, "DELETE", collaborator, path+"/condition/"+fmt.Sprint(moved.ID), nil, http.StatusForbidden)
			sendPassword(t, "DELETE", path+"/condition/"+fmt.Sprint(moved.ID), nil)

			send(t, "DELETE", writer, path+"/condition/"+fmt.Sprint(moved.ID), nil, http.StatusNoContent)
			assert.False(t, rule(t, repo3.ID, "release{,/**}").EnableStatusCheck)
			send(t, "DELETE", writer, path+"/condition/"+fmt.Sprint(moved.ID), nil, http.StatusNotFound)
		})
	})

	t.Run("pull requests", func(t *testing.T) {
		base := "/rest/api/1.0/projects/PLAT/repos/repo3/pull-requests"
		// a collaborator who writes the code (added by the branch rules test if it ran)
		user10 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 10})
		require.NoError(t, repo_module.AddCollaborator(ctx, repo3, user10, perm.AccessModeWrite))
		reviewer := getUserToken(t, "user10", auth_model.AccessTokenScopeWriteRepository)
		_, err := files_service.ChangeRepoFiles(ctx, repo3, admin, &files_service.ChangeRepoFilesOptions{
			Files:     []*files_service.ChangeRepoFile{{Operation: "create", TreePath: "topic.txt", ContentReader: strings.NewReader("topic")}},
			OldBranch: "master",
			NewBranch: "pr-topic",
		})
		require.NoError(t, err)
		pull := func(t *testing.T, v map[string]any) map[string]any {
			t.Helper()
			bitbucketShape(t, "pull-request", bitbucketExample(t, "pull-request"), v, "description", "closedDate", "lastReviewedCommit", "emailAddress", "mergeResult")
			return v
		}
		users := func(participants any) []string {
			out := []string{}
			for _, p := range toMaps(participants) {
				out = append(out, p["user"].(map[string]any)["name"].(string)+" "+p["status"].(string))
			}
			return out
		}
		ref := func(name string) map[string]any {
			return map[string]any{"id": "refs/heads/" + name, "repository": map[string]any{"slug": "repo3", "project": map[string]any{"key": "PLAT"}}}
		}

		// the fixtures' open pull request #2 (test_branch into master)
		values := page(t, get(t, owner, base, http.StatusOK), "pull-request", "description", "closedDate", "lastReviewedCommit", "emailAddress", "mergeResult")
		assert.Equal(t, []any{float64(2)}, field(values, "id"))
		assert.Equal(t, "refs/heads/test_branch", values[0]["fromRef"].(map[string]any)["id"])
		assert.Equal(t, "PLAT", values[0]["toRef"].(map[string]any)["repository"].(map[string]any)["project"].(map[string]any)["key"])
		errorOf(t, get(t, owner, base+"?state=NONE", http.StatusBadRequest))

		count := unittest.GetCount(t, &issues_model.PullRequest{BaseRepoID: repo3.ID})
		v := send(t, "POST", writer, base, map[string]any{
			"title": "Add the topic", "description": "Adds topic.txt", "fromRef": ref("pr-topic"), "toRef": ref("master"),
			"reviewers": []map[string]any{{"user": map[string]any{"name": "nobody"}}},
		}, http.StatusBadRequest)
		_, exception := errorOf(t, v)
		assert.Equal(t, "com.atlassian.bitbucket.pull.InvalidPullRequestReviewersException", exception)
		errorOf(t, send(t, "POST", writer, base, map[string]any{"title": "Elsewhere", "fromRef": map[string]any{"id": "refs/heads/pr-topic", "repository": map[string]any{"slug": "site", "project": map[string]any{"key": "PLAT"}}}}, http.StatusBadRequest))
		v = send(t, "POST", writer, base, map[string]any{
			"title": "Add the topic", "fromRef": ref("pr-topic"), "toRef": ref("master"),
			"reviewers": []map[string]any{{"user": map[string]any{"name": "user5"}}},
		}, http.StatusBadRequest)
		_, exception = errorOf(t, v)
		assert.Equal(t, "com.atlassian.bitbucket.pull.InvalidPullRequestReviewersException", exception, "user5 can't read the repository")
		assert.Equal(t, count, unittest.GetCount(t, &issues_model.PullRequest{BaseRepoID: repo3.ID}), "a refused create creates nothing")
		sendPassword(t, "POST", base, map[string]any{"title": "x", "fromRef": ref("pr-topic")})

		v = pull(t, send(t, "POST", writer, base, map[string]any{
			"title": "Add the topic", "description": "Adds topic.txt", "fromRef": ref("pr-topic"), "toRef": ref("master"),
			"reviewers": []map[string]any{{"user": map[string]any{"name": "user10"}}},
		}, http.StatusCreated))
		id := fmt.Sprint(v["id"])
		path := base + "/" + id
		assert.Equal(t, "OPEN", v["state"])
		assert.Equal(t, "Adds topic.txt", v["description"])
		assert.Equal(t, "pr-topic", v["fromRef"].(map[string]any)["displayId"])
		assert.Equal(t, "master", v["toRef"].(map[string]any)["displayId"])
		assert.Equal(t, "user2", v["author"].(map[string]any)["user"].(map[string]any)["name"])
		assert.Equal(t, []string{"user10 UNAPPROVED"}, users(v["reviewers"]))
		errorOf(t, send(t, "POST", writer, base, map[string]any{"title": "Again", "fromRef": ref("pr-topic"), "toRef": ref("master")}, http.StatusConflict))

		assert.Equal(t, v["id"], pull(t, get(t, owner, path, http.StatusOK))["id"])
		message, exception := errorOf(t, get(t, owner, base+"/999", http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.pull.NoSuchPullRequestException", exception)
		assert.Contains(t, message, "999")
		hidden, _ := errorOf(t, get(t, other, path, http.StatusNotFound))
		assert.Equal(t, "Repository PLAT/repo3 does not exist.", hidden)
		assert.Equal(t, []any{v["id"], float64(2)}, field(page(t, get(t, owner, base+"?at=refs/heads/master", http.StatusOK), "pull-request", "description", "closedDate", "lastReviewedCommit", "emailAddress", "mergeResult"), "id"))
		assert.Equal(t, []any{float64(2), v["id"]}, field(toMaps(get(t, owner, base+"?order=OLDEST", http.StatusOK)["values"]), "id"))
		assert.Equal(t, []any{v["id"]}, field(toMaps(get(t, owner, base+"?direction=OUTGOING&at=pr-topic", http.StatusOK)["values"]), "id"))

		// updates name the version they are based on
		version := v["version"].(float64)
		errorOf(t, send(t, "PUT", writer, path, map[string]any{"title": "No version"}, http.StatusBadRequest))
		stale := send(t, "PUT", writer, path, map[string]any{"title": "Stale", "version": version + 5}, http.StatusConflict)
		bitbucketShape(t, "out-of-date", bitbucketExample(t, "pull-request-out-of-date"), stale)
		assert.EqualValues(t, int64(version), stale["errors"].([]any)[0].(map[string]any)["currentVersion"])
		v = pull(t, send(t, "PUT", writer, path, map[string]any{"title": "Add the topic file", "description": "Adds it", "draft": true, "reviewers": []any{}, "version": version}, http.StatusOK))
		assert.Equal(t, "WIP: Add the topic file", v["title"])
		assert.Equal(t, true, v["draft"])
		assert.Equal(t, "Adds it", v["description"])
		assert.Empty(t, v["reviewers"], "the pending request of user10 is withdrawn")
		assert.Greater(t, v["version"].(float64), version)
		bitbucketShape(t, "out-of-date", bitbucketExample(t, "pull-request-out-of-date"), send(t, "PUT", writer, path, map[string]any{"title": "Twice", "version": version}, http.StatusConflict))
		version = v["version"].(float64)
		v = pull(t, send(t, "PUT", writer, path, map[string]any{"draft": false, "reviewers": []map[string]any{{"user": map[string]any{"slug": "user10"}}}, "version": version}, http.StatusOK))
		assert.Equal(t, "Add the topic file", v["title"])
		assert.Equal(t, []string{"user10 UNAPPROVED"}, users(v["reviewers"]))
		otherWriter := getUserToken(t, "user5", auth_model.AccessTokenScopeWriteRepository)
		send(t, "PUT", otherWriter, path, map[string]any{"title": "x", "version": v["version"]}, http.StatusNotFound)

		t.Run("participants", func(t *testing.T) {
			p := send(t, "PUT", reviewer, path+"/participants/user10", map[string]any{"status": "APPROVED"}, http.StatusOK)
			bitbucketShape(t, "participant", bitbucketExample(t, "participant"), p, "emailAddress")
			assert.Equal(t, true, p["approved"])
			assert.Equal(t, "REVIEWER", p["role"])
			assert.NotEmpty(t, p["lastReviewedCommit"])
			list := get(t, owner, path+"/participants", http.StatusOK)
			values := page(t, list, "participant", "emailAddress", "lastReviewedCommit")
			assert.Equal(t, []string{"user2 UNAPPROVED", "user10 APPROVED"}, users(list["values"]))
			assert.Equal(t, []any{"AUTHOR", "REVIEWER"}, field(values, "role"))

			assert.Equal(t, "NEEDS_WORK", send(t, "PUT", reviewer, path+"/participants/user10", map[string]any{"status": "NEEDS_WORK"}, http.StatusOK)["status"])
			assert.Equal(t, []string{"user10 NEEDS_WORK"}, users(get(t, owner, path, http.StatusOK)["reviewers"]))
			assert.Equal(t, "UNAPPROVED", send(t, "DELETE", reviewer, path+"/approve", nil, http.StatusOK)["status"])
			assert.NotContains(t, users(get(t, owner, path, http.StatusOK)["reviewers"]), "user10 NEEDS_WORK")
			assert.Equal(t, "APPROVED", send(t, "POST", reviewer, path+"/approve", nil, http.StatusOK)["status"])

			// a status change would submit the reviewer's pending review: refused, the drafts stay drafts
			index, err := strconv.ParseInt(id, 10, 64)
			require.NoError(t, err)
			issue, err := issues_model.GetIssueByIndex(ctx, repo3.ID, index)
			require.NoError(t, err)
			pending, err := issues_model.CreateReview(ctx, issues_model.CreateReviewOptions{Type: issues_model.ReviewTypePending, Reviewer: user10, Issue: issue})
			require.NoError(t, err)
			for _, req := range []struct{ method, path string }{{"POST", "/approve"}, {"PUT", "/participants/user10"}} {
				_, exception := errorOf(t, send(t, req.method, reviewer, path+req.path, map[string]any{"status": "NEEDS_WORK"}, http.StatusConflict))
				assert.Equal(t, "com.atlassian.bitbucket.pull.IllegalPullRequestStateException", exception)
			}
			assert.Equal(t, issues_model.ReviewTypePending, unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: pending.ID}).Type)
			require.NoError(t, issues_model.DeleteReview(ctx, pending))
			assert.Equal(t, []string{"user10 APPROVED"}, users(get(t, owner, path, http.StatusOK)["reviewers"]))

			// only your own status, and never the author's
			send(t, "PUT", writer, path+"/participants/user10", map[string]any{"status": "APPROVED"}, http.StatusForbidden)
			errorOf(t, send(t, "PUT", writer, path+"/participants/user2", map[string]any{"status": "APPROVED"}, http.StatusBadRequest))
			errorOf(t, send(t, "PUT", reviewer, path+"/participants/user10", map[string]any{"status": "MAYBE"}, http.StatusBadRequest))

			// assigning and removing reviewers
			errorOf(t, send(t, "POST", writer, path+"/participants", map[string]any{"user": map[string]any{"name": "user10"}, "role": "PARTICIPANT"}, http.StatusBadRequest))
			assert.Equal(t, "APPROVED", send(t, "POST", writer, path+"/participants", map[string]any{"user": map[string]any{"name": "user10"}, "role": "REVIEWER"}, http.StatusOK)["status"])
			errorOf(t, send(t, "POST", writer, path+"/participants", map[string]any{"user": map[string]any{"name": "user5"}, "role": "REVIEWER"}, http.StatusBadRequest))
			send(t, "DELETE", writer, path+"/participants/nobody", nil, http.StatusNotFound)
			sendPassword(t, "POST", path+"/approve", nil)
		})

		t.Run("decline and reopen", func(t *testing.T) {
			version := get(t, owner, path, http.StatusOK)["version"].(float64)
			bitbucketShape(t, "out-of-date", bitbucketExample(t, "pull-request-out-of-date"), send(t, "POST", writer, fmt.Sprintf("%s/decline?version=%d", path, int64(version)+3), nil, http.StatusConflict))
			v := pull(t, send(t, "POST", writer, fmt.Sprintf("%s/decline?version=%d", path, int64(version)), nil, http.StatusOK))
			assert.Equal(t, "DECLINED", v["state"])
			assert.Equal(t, true, v["closed"])
			assert.NotZero(t, v["closedDate"])
			_, exception := errorOf(t, send(t, "POST", writer, path+"/decline", nil, http.StatusConflict))
			assert.Equal(t, "com.atlassian.bitbucket.pull.IllegalPullRequestStateException", exception)
			assert.Equal(t, []any{v["id"]}, field(toMaps(get(t, owner, base+"?state=DECLINED", http.StatusOK)["values"]), "id"))
			send(t, "POST", reviewer, path+"/approve", nil, http.StatusConflict)
			v = pull(t, send(t, "POST", writer, path+"/reopen", map[string]any{"version": v["version"]}, http.StatusOK))
			assert.Equal(t, "OPEN", v["state"])
			errorOf(t, send(t, "POST", writer, path+"/reopen", nil, http.StatusConflict))
			sendPassword(t, "POST", path+"/decline", nil)
		})

		t.Run("comments", func(t *testing.T) {
			user8 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 8})
			require.NoError(t, repo_module.AddCollaborator(ctx, repo3, user8, perm.AccessModeRead))
			readerWriter := getUserToken(t, "user8", auth_model.AccessTokenScopeWriteRepository)
			comment := func(t *testing.T, v map[string]any) map[string]any {
				t.Helper()
				bitbucketShape(t, "comment", bitbucketExample(t, "comment"), v, "anchor", "emailAddress")
				return v
			}

			c := comment(t, send(t, "POST", reviewer, path+"/comments", map[string]any{"text": "Looks fine"}, http.StatusCreated))
			assert.Equal(t, "Looks fine", c["text"])
			assert.Equal(t, "user10", c["author"].(map[string]any)["name"])
			assert.Nil(t, c["anchor"])
			cPath := fmt.Sprintf("%s/comments/%v", path, c["id"])
			assert.Equal(t, c["id"], comment(t, get(t, owner, cPath, http.StatusOK))["id"])
			_, exception := errorOf(t, get(t, owner, path+"/comments/99999", http.StatusNotFound))
			assert.Equal(t, "com.atlassian.bitbucket.comment.NoSuchCommentException", exception)
			get(t, owner, base+"/2/comments/"+fmt.Sprint(c["id"]), http.StatusNotFound)
			errorOf(t, get(t, other, cPath, http.StatusNotFound))
			errorOf(t, send(t, "POST", reviewer, path+"/comments", map[string]any{"text": " "}, http.StatusBadRequest))
			sendPassword(t, "POST", path+"/comments", map[string]any{"text": "x"})

			// a comment on a line of the diff, and a reply to it
			code := comment(t, send(t, "POST", readerWriter, path+"/comments", map[string]any{
				"text": "Why this file?", "anchor": map[string]any{"path": "topic.txt", "line": 1, "lineType": "ADDED", "fileType": "TO"},
			}, http.StatusCreated))
			assert.Equal(t, map[string]any{"path": "topic.txt", "line": float64(1), "lineType": "ADDED", "fileType": "TO", "diffType": "EFFECTIVE"}, code["anchor"])
			reply := comment(t, send(t, "POST", writer, path+"/comments", map[string]any{"text": "For the topic.", "parent": map[string]any{"id": code["id"]}}, http.StatusCreated))
			assert.Equal(t, code["anchor"], reply["anchor"])
			errorOf(t, send(t, "POST", writer, path+"/comments", map[string]any{"text": "Reply", "parent": map[string]any{"id": c["id"]}}, http.StatusBadRequest))

			// an anchor must be a line of a file the pull request changes, on that side
			for _, anchor := range []map[string]any{
				{"path": "README.md", "line": 1},
				{"path": "topic.txt", "line": 2},
				{"path": "topic.txt", "line": 1, "fileType": "FROM", "lineType": "REMOVED"},
				{"path": "../topic.txt", "line": 1},
			} {
				errorOf(t, send(t, "POST", writer, path+"/comments", map[string]any{"text": "Where?", "anchor": anchor}, http.StatusBadRequest))
			}

			// while the pull request has no pull ref, a line comment is refused: the server has no error
			pullRef := "refs/pull/" + id + "/head"
			pullHead, _, runErr := git.NewCommand(ctx, "rev-parse").AddDynamicArguments(pullRef).RunStdString(&git.RunOpts{Dir: repo3.RepoPath()})
			require.NoError(t, runErr)
			_, _, runErr = git.NewCommand(ctx, "update-ref", "--no-deref", "-d").AddDynamicArguments(pullRef).RunStdString(&git.RunOpts{Dir: repo3.RepoPath()})
			require.NoError(t, runErr)
			_, exception = errorOf(t, send(t, "POST", writer, path+"/comments", map[string]any{
				"text": "No head", "anchor": map[string]any{"path": "topic.txt", "line": 1},
			}, http.StatusConflict))
			assert.Equal(t, "com.atlassian.bitbucket.pull.IllegalPullRequestStateException", exception)
			_, _, runErr = git.NewCommand(ctx, "update-ref").AddDynamicArguments(pullRef, strings.TrimSpace(pullHead)).RunStdString(&git.RunOpts{Dir: repo3.RepoPath()})
			require.NoError(t, runErr)

			// a new line comment would submit the doer's pending review: refused, while a reply leaves it pending
			index, err := strconv.ParseInt(id, 10, 64)
			require.NoError(t, err)
			issue, err := issues_model.GetIssueByIndex(ctx, repo3.ID, index)
			require.NoError(t, err)
			owner2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
			pending, err := issues_model.CreateReview(ctx, issues_model.CreateReviewOptions{Type: issues_model.ReviewTypePending, Reviewer: owner2, Issue: issue})
			require.NoError(t, err)
			_, exception = errorOf(t, send(t, "POST", writer, path+"/comments", map[string]any{
				"text": "Draft", "anchor": map[string]any{"path": "topic.txt", "line": 1},
			}, http.StatusConflict))
			assert.Equal(t, "com.atlassian.bitbucket.pull.IllegalPullRequestStateException", exception)
			comment(t, send(t, "POST", writer, path+"/comments", map[string]any{"text": "Another reply", "parent": map[string]any{"id": code["id"]}}, http.StatusCreated))
			assert.Equal(t, issues_model.ReviewTypePending, unittest.AssertExistsAndLoadBean(t, &issues_model.Review{ID: pending.ID}).Type, "the drafts stay drafts")
			require.NoError(t, issues_model.DeleteReview(ctx, pending))
			errorOf(t, send(t, "POST", writer, path+"/comments", map[string]any{"text": "File", "anchor": map[string]any{"path": "topic.txt"}}, http.StatusBadRequest))

			// edits name the version; only the poster or a writer of pull requests changes a comment
			errorOf(t, send(t, "PUT", reviewer, cPath, map[string]any{"text": "No version"}, http.StatusBadRequest))
			edited := comment(t, send(t, "PUT", reviewer, cPath, map[string]any{"text": "Looks fine to me", "version": c["version"]}, http.StatusOK))
			assert.Equal(t, "Looks fine to me", edited["text"])
			assert.Greater(t, edited["version"].(float64), c["version"].(float64))
			_, exception = errorOf(t, send(t, "PUT", reviewer, cPath, map[string]any{"text": "Stale", "version": c["version"]}, http.StatusConflict))
			assert.Equal(t, "com.atlassian.bitbucket.comment.CommentOutOfDateException", exception)
			errorOf(t, send(t, "PUT", readerWriter, cPath, map[string]any{"text": "Not mine", "version": edited["version"]}, http.StatusForbidden))
			assert.Equal(t, false, comment(t, get(t, readerWriter, cPath, http.StatusOK))["permittedOperations"].(map[string]any)["editable"])
			errorOf(t, send(t, "DELETE", reviewer, fmt.Sprintf("%s?version=%v", cPath, c["version"]), nil, http.StatusConflict))
			errorOf(t, send(t, "DELETE", readerWriter, cPath, nil, http.StatusForbidden))
			send(t, "DELETE", reviewer, fmt.Sprintf("%s?version=%v", cPath, edited["version"]), nil, http.StatusNoContent)
			get(t, owner, cPath, http.StatusNotFound)
		})

		t.Run("activities", func(t *testing.T) {
			all := page(t, get(t, owner, path+"/activities?limit=100", http.StatusOK), "activity", "comment", "commentAction", "commentAnchor", "anchor", "emailAddress")
			actions := field(all, "action")
			assert.Equal(t, "OPENED", actions[len(actions)-1])
			for _, want := range []string{"COMMENTED", "APPROVED", "UNAPPROVED", "DECLINED", "REOPENED", "UPDATED"} {
				assert.Contains(t, actions, want)
			}
			assert.Equal(t, "COMMENTED", actions[0], "newest first: the last reply")
			assert.Equal(t, "Another reply", all[0]["comment"].(map[string]any)["text"])
			assert.Equal(t, "topic.txt", all[0]["commentAnchor"].(map[string]any)["path"])
			for _, a := range all {
				if a["comment"] != nil {
					assert.NotEqual(t, "Looks fine to me", a["comment"].(map[string]any)["text"], "a deleted comment is no activity")
				}
			}
			// paging one at a time gives the same list, the opening on the last page
			paged := []any{}
			for start := 0; ; {
				v := get(t, owner, fmt.Sprintf("%s/activities?limit=1&start=%d", path, start), http.StatusOK)
				paged = append(paged, field(toMaps(v["values"]), "action")...)
				if v["isLastPage"].(bool) {
					break
				}
				start = int(v["nextPageStart"].(float64))
			}
			assert.Equal(t, actions, paged)
			assert.Empty(t, get(t, owner, fmt.Sprintf("%s/activities?start=%d", path, len(all)+1), http.StatusOK)["values"])
		})

		t.Run("diff", func(t *testing.T) {
			values := page(t, get(t, owner, path+"/changes", http.StatusOK), "change", "srcPath", "extension")
			require.Len(t, values, 1)
			assert.Equal(t, "ADD", values[0]["type"])
			assert.Equal(t, "topic.txt", values[0]["path"].(map[string]any)["toString"])
			commits := page(t, get(t, owner, path+"/commits", http.StatusOK), "commit")
			require.Len(t, commits, 1)
			pr := get(t, owner, path, http.StatusOK)
			assert.Equal(t, pr["fromRef"].(map[string]any)["latestCommit"], commits[0]["id"])
			v := get(t, owner, path+"/diff", http.StatusOK)
			bitbucketShape(t, "diff", bitbucketExample(t, "diff"), v, "source", "destination", "context", "binary", "extension")
			assert.Equal(t, commits[0]["id"], v["toHash"])
			require.Len(t, toMaps(v["diffs"]), 1)
			assert.Empty(t, get(t, owner, path+"/diff/other.txt", http.StatusOK)["diffs"])
			get(t, other, path+"/diff", http.StatusNotFound)

			// without refs/pull/N/head the source branch stands in; without both, a Bitbucket 404
			updateRef := func(ref, sha string) {
				t.Helper()
				cmd := git.NewCommand(ctx, "update-ref")
				if sha == "" {
					cmd.AddArguments("-d").AddDynamicArguments(ref)
				} else {
					cmd.AddDynamicArguments(ref, sha)
				}
				_, _, err := cmd.RunStdString(&git.RunOpts{Dir: repo3.RepoPath()})
				require.NoError(t, err)
			}
			pullRef, head := "refs/pull/"+id+"/head", commits[0]["id"].(string)
			updateRef(pullRef, "")
			defer updateRef(pullRef, head)
			assert.Len(t, page(t, get(t, owner, path+"/changes", http.StatusOK), "change", "srcPath", "extension"), 1)
			updateRef("refs/heads/pr-topic", "")
			defer updateRef("refs/heads/pr-topic", head)
			for _, p := range []string{"/changes", "/commits", "/diff"} {
				_, exception := errorOf(t, get(t, owner, path+p, http.StatusNotFound))
				assert.Equal(t, "com.atlassian.bitbucket.commit.NoSuchCommitException", exception)
			}
			_, exception := errorOf(t, send(t, "POST", reviewer, path+"/approve", nil, http.StatusNotFound))
			assert.Equal(t, "com.atlassian.bitbucket.commit.NoSuchCommitException", exception, "a review needs the pull request's own head")
		})

		t.Run("merge", func(t *testing.T) {
			version := get(t, owner, path, http.StatusOK)["version"].(float64)
			v := pull(t, send(t, "PUT", writer, path, map[string]any{"draft": true, "version": version}, http.StatusOK))
			status := get(t, writer, path+"/merge", http.StatusOK)
			bitbucketShape(t, "merge status", bitbucketExample(t, "merge-status"), status)
			assert.Equal(t, false, status["canMerge"])
			assert.Contains(t, field(toMaps(status["vetoes"]), "summaryMessage"), "Work in progress")
			vetoed := send(t, "POST", writer, path+"/merge", map[string]any{"version": v["version"]}, http.StatusConflict)
			bitbucketShape(t, "vetoed", bitbucketExample(t, "pull-request-merge-vetoed"), vetoed)
			assert.Equal(t, "OPEN", get(t, owner, path, http.StatusOK)["state"])

			v = pull(t, send(t, "PUT", writer, path, map[string]any{"draft": false, "version": v["version"]}, http.StatusOK))
			status = get(t, writer, path+"/merge", http.StatusOK)
			assert.Equal(t, true, status["canMerge"], "%v", status["vetoes"])
			assert.Empty(t, status["vetoes"])
			assert.Equal(t, "CLEAN", status["outcome"])

			errorOf(t, send(t, "POST", writer, path+"/merge", map[string]any{"strategyId": "ff", "version": v["version"]}, http.StatusBadRequest))

			// the status needs a signed-in user (here on the repository made public for a moment)
			setPrivate := func(private bool) {
				_, err := db.GetEngine(ctx).Exec("UPDATE repository SET is_private = ? WHERE id = ?", private, repo3.ID)
				require.NoError(t, err)
			}
			setPrivate(false)
			func() {
				defer setPrivate(true)
				assert.Empty(t, get(t, "", path, http.StatusOK)["author"].(map[string]any)["user"].(map[string]any)["emailAddress"], "no addresses for anonymous readers")
				errorOf(t, get(t, "", path+"/merge", http.StatusUnauthorized))
			}()

			// a version in a body that isn't JSON is refused, never skipped
			stale := fmt.Sprintf(`{"version": %d}`, int64(v["version"].(float64))+4)
			for _, p := range []string{"/merge", "/decline"} {
				req := NewRequestWithBody(t, "POST", path+p, strings.NewReader(stale)).AddTokenAuth(writer)
				req.Header.Set("Content-Type", "text/plain")
				MakeRequest(t, req, http.StatusUnsupportedMediaType)
			}
			bitbucketShape(t, "out-of-date", bitbucketExample(t, "pull-request-out-of-date"),
				func() map[string]any {
					var out map[string]any
					resp := MakeRequest(t, NewRequestWithBody(t, "POST", path+"/merge", strings.NewReader(stale)).AddTokenAuth(writer), http.StatusConflict)
					require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &out))
					return out
				}())

			// a reader can't merge, decline or edit, and never moves the version
			reader := getUserToken(t, "user8", auth_model.AccessTokenScopeWriteRepository)
			bitbucketShape(t, "vetoed", bitbucketExample(t, "pull-request-merge-vetoed"),
				send(t, "POST", reader, path+"/merge", map[string]any{"version": v["version"]}, http.StatusConflict))
			for _, version := range []any{v["version"], v["version"].(float64) + 7} { // a stale one too: no version claim
				errorOf(t, send(t, "POST", reader, path+"/decline", map[string]any{"version": version}, http.StatusForbidden))
				errorOf(t, send(t, "PUT", reader, path, map[string]any{"title": "Mine", "version": version}, http.StatusForbidden))
			}
			assert.Equal(t, v["version"], get(t, owner, path, http.StatusOK)["version"])

			// a target branch that requires the merge queue vetoes the merge here
			queue := &git_model.ProtectedBranch{OrgID: org3.ID, RuleName: "master", RequireMergeQueue: true}
			require.NoError(t, db.Insert(ctx, queue))
			status = get(t, writer, path+"/merge", http.StatusOK)
			assert.Equal(t, false, status["canMerge"])
			assert.Contains(t, field(toMaps(status["vetoes"]), "summaryMessage"), "Merge queue")
			bitbucketShape(t, "vetoed", bitbucketExample(t, "pull-request-merge-vetoed"),
				send(t, "POST", writer, path+"/merge", map[string]any{"version": v["version"]}, http.StatusConflict))
			_, err := db.DeleteByID[git_model.ProtectedBranch](ctx, queue.ID)
			require.NoError(t, err)
			bitbucketShape(t, "out-of-date", bitbucketExample(t, "pull-request-out-of-date"),
				send(t, "POST", writer, fmt.Sprintf("%s/merge?version=%d", path, int64(v["version"].(float64))+4), nil, http.StatusConflict))
			sendPassword(t, "POST", path+"/merge", nil)
			assert.Equal(t, "OPEN", get(t, owner, path, http.StatusOK)["state"])

			v = pull(t, send(t, "POST", writer, path+"/merge", map[string]any{"strategyId": "no-ff", "message": "Merge the topic\n\nWith topic.txt", "version": v["version"]}, http.StatusOK))
			assert.Equal(t, "MERGED", v["state"])
			assert.Equal(t, true, v["closed"])
			pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: repo3.ID, Index: int64(v["id"].(float64))})
			gitRepo, err := gitrepo.OpenRepository(ctx, repo3)
			require.NoError(t, err)
			defer gitRepo.Close()
			merged, err := gitRepo.GetCommit(pr.MergedCommitID)
			require.NoError(t, err)
			assert.Equal(t, "Merge the topic\n\nWith topic.txt\n", merged.CommitMessage)
			assert.Equal(t, 2, merged.ParentCount(), "no-ff is a merge commit")
			_, exception := errorOf(t, send(t, "POST", writer, path+"/merge", nil, http.StatusConflict))
			assert.Equal(t, "com.atlassian.bitbucket.pull.IllegalPullRequestStateException", exception)
			assert.Contains(t, field(toMaps(get(t, owner, path+"/activities", http.StatusOK)["values"]), "action"), "MERGED")

			// a merged pull request without its ref never shows its source branch, which may have moved on
			pullRef := "refs/pull/" + id + "/head"
			headID, err := gitRepo.GetRefCommitID(pullRef)
			require.NoError(t, err)
			_, _, err = git.NewCommand(ctx, "update-ref", "-d").AddDynamicArguments(pullRef).RunStdString(&git.RunOpts{Dir: repo3.RepoPath()})
			require.NoError(t, err)
			_, exception = errorOf(t, get(t, owner, path+"/changes", http.StatusNotFound))
			assert.Equal(t, "com.atlassian.bitbucket.commit.NoSuchCommitException", exception)
			_, _, err = git.NewCommand(ctx, "update-ref").AddDynamicArguments(pullRef, headID).RunStdString(&git.RunOpts{Dir: repo3.RepoPath()})
			require.NoError(t, err)
			assert.Equal(t, []any{v["id"]}, field(toMaps(get(t, owner, base+"?state=MERGED", http.StatusOK)["values"]), "id"))
		})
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

	t.Run("users", func(t *testing.T) {
		userScope := []auth_model.AccessTokenScope{auth_model.AccessTokenScopeReadUser}
		reader := getUserToken(t, "user5", userScope...)
		names := func(v map[string]any) []any {
			return field(page(t, v, "user", "emailAddress"), "name")
		}
		// visible users only: user31 is private, user33 limited (signed-in users only)
		visible := names(get(t, reader, "/rest/api/1.0/users?filter=user3", http.StatusOK))
		assert.Contains(t, visible, "user33")
		assert.NotContains(t, visible, "user31")
		assert.NotContains(t, visible, "org3")
		assert.NotContains(t, names(get(t, "", "/rest/api/1.0/users?filter=user3", http.StatusOK)), "user33")
		public := getUserToken(t, "user5", auth_model.AccessTokenScopeReadUser, auth_model.AccessTokenScopePublicOnly)
		assert.NotContains(t, names(get(t, public, "/rest/api/1.0/users?filter=user3", http.StatusOK)), "user33")
		// a private email address matches nobody's filter but the user's own and an admin's
		assert.Empty(t, names(get(t, reader, "/rest/api/1.0/users?filter=user2@example.com", http.StatusOK)))
		admin := getUserToken(t, "user1", userScope...)
		assert.Equal(t, []any{"user2"}, names(get(t, admin, "/rest/api/1.0/users?filter=user2@example.com", http.StatusOK)))
		// an anonymous caller can't confirm that an address belongs to an account, even a public one
		assert.Equal(t, []any{"user5"}, names(get(t, reader, "/rest/api/1.0/users?filter=user5@example.com", http.StatusOK)))
		assert.Empty(t, names(get(t, "", "/rest/api/1.0/users?filter=user5@example.com", http.StatusOK)))

		v := get(t, reader, "/rest/api/1.0/users?filter=user&limit=2", http.StatusOK)
		page(t, v, "user", "emailAddress")
		assert.EqualValues(t, 2, v["nextPageStart"])
		v = get(t, reader, "/rest/api/1.0/users?start=99999999999999", http.StatusOK)
		assert.Empty(t, page(t, v, "user"))
		assert.Equal(t, true, v["isLastPage"])
		for _, filter := range []string{"permission=REPO_READ", "permission.1=REPO_READ", "group=devs"} {
			errorOf(t, get(t, reader, "/rest/api/1.0/users?"+filter, http.StatusBadRequest))
		}
		// the native token scopes apply
		get(t, owner, "/rest/api/1.0/users", http.StatusForbidden)

		v = get(t, reader, "/rest/api/latest/users/user5", http.StatusOK)
		bitbucketShape(t, "user", bitbucketExample(t, "user"), v)
		assert.Equal(t, "user5@example.com", v["emailAddress"])
		assert.Equal(t, setting.AppURL+"user5", v["links"].(map[string]any)["self"].([]any)[0].(map[string]any)["href"])
		// the native API's email rule: user2 keeps it private, anonymous callers see none
		assert.NotContains(t, get(t, reader, "/rest/api/1.0/users/USER2", http.StatusOK), "emailAddress")
		assert.NotContains(t, get(t, "", "/rest/api/1.0/users/user5", http.StatusOK), "emailAddress")
		assert.Equal(t, "user33", get(t, reader, "/rest/api/1.0/users/user33", http.StatusOK)["name"])
		assert.Equal(t, "user31", get(t, admin, "/rest/api/1.0/users/user31", http.StatusOK)["name"])
		// a user the caller can't see answers exactly like a missing one; an organization is no user
		// a private user only to themselves and site administrators, not to the users they follow (user31 follows
		// user33) or share an organization with
		assert.Equal(t, "user31", get(t, getUserToken(t, "user31", userScope...), "/rest/api/1.0/users/user31", http.StatusOK)["name"])
		follower := getUserToken(t, "user33", userScope...)
		for _, c := range []struct{ token, slug string }{{reader, "user31"}, {follower, "user31"}, {"", "user33"}, {public, "user33"}, {reader, "org3"}, {reader, "nobody"}} {
			message, exception := errorOf(t, get(t, c.token, "/rest/api/1.0/users/"+c.slug, http.StatusNotFound))
			assert.Equal(t, "User "+c.slug+" does not exist.", message)
			assert.Equal(t, "com.atlassian.bitbucket.user.NoSuchUserException", exception)
		}
	})

	t.Run("ssh keys", func(t *testing.T) {
		keys := "/rest/ssh/1.0/keys"
		mine := getUserToken(t, "user5", auth_model.AccessTokenScopeWriteUser)
		other := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteUser)
		text, _ := newTestSSHKey(t)
		v := send(t, "POST", mine, keys, map[string]any{"text": text + " me@laptop", "expiryDays": 30}, http.StatusCreated)
		bitbucketShape(t, "key", bitbucketExample(t, "ssh-key"), v, "lastAuthenticated")
		assert.Equal(t, "me@laptop", v["label"])
		assert.Equal(t, "ED25519", v["algorithmType"])
		assert.EqualValues(t, 30, v["expiryDays"])
		id := int64(v["id"].(float64))
		key := unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{ID: id, OwnerID: 5})
		assert.Equal(t, strings.TrimPrefix(key.Fingerprint, "SHA256:"), v["fingerprint"])
		assert.NotZero(t, key.ExpiresUnix)

		// the native checks: key content, duplicates, labels
		send(t, "POST", mine, keys, map[string]any{"text": "ssh-ed25519 not-a-key"}, http.StatusUnprocessableEntity)
		send(t, "POST", mine, keys, map[string]any{"text": text, "label": "again"}, http.StatusUnprocessableEntity)
		text2, _ := newTestSSHKey(t)
		send(t, "POST", mine, keys, map[string]any{"text": text2, "label": strings.Repeat("l", 256)}, http.StatusBadRequest)
		send(t, "POST", mine, keys, map[string]any{"text": text2, "expiryDays": -1}, http.StatusBadRequest)
		send(t, "POST", mine, keys, map[string]any{"text": text2, "expiryDays": 36501}, http.StatusBadRequest)
		// a default label that another key of the user has, or an SSH2 block (no comment), gets the fingerprint
		text3, _ := newTestSSHKey(t)
		v = send(t, "POST", mine, keys, map[string]any{"text": text3 + " me@laptop"}, http.StatusCreated)
		assert.Equal(t, "SHA256:"+v["fingerprint"].(string), v["label"])
		send(t, "DELETE", mine, fmt.Sprintf("%s/%v", keys, v["id"]), nil, http.StatusNoContent)
		text4, _ := newTestSSHKey(t)
		block := "---- BEGIN SSH2 PUBLIC KEY ----\nComment: \"an SSH2 key\"\n" + strings.Fields(text4)[1] + "\n---- END SSH2 PUBLIC KEY ----\n"
		v = send(t, "POST", mine, keys, map[string]any{"text": block}, http.StatusCreated)
		assert.Equal(t, "SHA256:"+v["fingerprint"].(string), v["label"])
		send(t, "DELETE", mine, fmt.Sprintf("%s/%v", keys, v["id"]), nil, http.StatusNoContent)
		sendPassword(t, "POST", keys, map[string]any{"text": text2})

		v = get(t, mine, keys+"?limit=1", http.StatusOK)
		assert.Equal(t, []any{float64(id)}, field(page(t, v, "ssh-key", "lastAuthenticated"), "id"))
		assert.EqualValues(t, id, get(t, mine, fmt.Sprintf("%s/%d", keys, id), http.StatusOK)["id"])
		assert.EqualValues(t, id, get(t, mine, fmt.Sprintf("%s?user=user5", keys), http.StatusOK)["values"].([]any)[0].(map[string]any)["id"])
		assert.Empty(t, page(t, get(t, mine, keys+"?start=99999999999999", http.StatusOK), "ssh-key"))

		// another user's key answers like a missing one; another user's keys are a site administrator's
		hidden := get(t, other, fmt.Sprintf("%s/%d", keys, id), http.StatusNotFound)
		missing := get(t, other, keys+"/99999", http.StatusNotFound)
		message, _ := errorOf(t, missing)
		assert.Equal(t, "SSH key 99999 does not exist.", message)
		assert.Equal(t, missing["errors"].([]any)[0].(map[string]any)["exceptionName"], hidden["errors"].([]any)[0].(map[string]any)["exceptionName"])
		send(t, "DELETE", other, fmt.Sprintf("%s/%d", keys, id), nil, http.StatusNotFound)
		get(t, other, keys+"?user=user5", http.StatusForbidden)
		send(t, "POST", other, keys+"?user=user5", map[string]any{"text": text2}, http.StatusForbidden)
		send(t, "DELETE", other, keys+"?user=user5", nil, http.StatusForbidden)
		// an administrator needs a token of the admin scope for them
		adminUser := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteUser)
		get(t, adminUser, keys+"?user=user5", http.StatusForbidden)
		get(t, adminUser, fmt.Sprintf("%s/%d", keys, id), http.StatusForbidden)
		adminFull := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteUser, auth_model.AccessTokenScopeWriteAdmin)
		assert.Len(t, page(t, get(t, adminFull, keys+"?userName=user5", http.StatusOK), "ssh-key", "lastAuthenticated"), 1)
		v = send(t, "POST", adminFull, keys+"?user=user5", map[string]any{"text": text2, "label": "added by admin"}, http.StatusCreated)
		unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{ID: int64(v["id"].(float64)), OwnerID: 5})
		get(t, adminFull, keys+"?user=nobody", http.StatusNotFound)
		get(t, adminFull, keys+"?user=org3", http.StatusNotFound)

		send(t, "DELETE", mine, fmt.Sprintf("%s/%d", keys, id), nil, http.StatusNoContent)
		unittest.AssertNotExistsBean(t, &asymkey_model.PublicKey{ID: id})
		get(t, mine, fmt.Sprintf("%s/%d", keys, id), http.StatusNotFound)
		send(t, "DELETE", adminFull, keys+"?user=user5", nil, http.StatusNoContent)
		assert.Empty(t, page(t, get(t, mine, keys, http.StatusOK), "ssh-key"))
		// a token without the user scope can't reach them
		get(t, owner, keys, http.StatusForbidden)
	})

	t.Run("admin", func(t *testing.T) {
		admin := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteAdmin)
		notAdmin := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteAdmin)
		for _, path := range []string{"/rest/api/1.0/admin/users", "/rest/api/1.0/admin/groups"} {
			_, exception := errorOf(t, get(t, notAdmin, path, http.StatusForbidden))
			assert.Equal(t, "com.atlassian.bitbucket.AuthorisationException", exception)
			get(t, writer, path, http.StatusForbidden)
		}
		send(t, "POST", notAdmin, "/rest/api/1.0/admin/groups?name=nope", nil, http.StatusForbidden)

		users := page(t, get(t, admin, "/rest/api/1.0/admin/users?filter=user2@example.com", http.StatusOK), "detailed-user")
		require.Len(t, users, 1)
		assert.Equal(t, "user2@example.com", users[0]["emailAddress"])
		assert.Equal(t, "gitdepo internal directory", users[0]["directoryName"])
		assert.Equal(t, true, users[0]["deletable"])
		// private users too
		assert.Equal(t, []any{"user31"}, field(page(t, get(t, admin, "/rest/api/1.0/admin/users?filter=user31", http.StatusOK), "detailed-user", "lastAuthenticationTimestamp"), "name"))
		v := get(t, admin, "/rest/api/1.0/admin/users?start=99999999999999", http.StatusOK)
		assert.Empty(t, page(t, v, "detailed-user"))

		groups := "/rest/api/1.0/admin/groups"
		v = send(t, "POST", admin, groups+"?name=bb-team", nil, http.StatusOK)
		bitbucketShape(t, "group", bitbucketExample(t, "detailed-group"), v)
		send(t, "POST", admin, groups+"?name=BB-team", nil, http.StatusConflict)
		send(t, "POST", admin, groups+"?name=bad%20name", nil, http.StatusBadRequest)
		send(t, "POST", admin, groups, nil, http.StatusBadRequest)
		assert.Equal(t, []any{"bb-team"}, field(page(t, get(t, admin, groups+"?filter=bb", http.StatusOK), "detailed-group"), "name"))

		send(t, "POST", admin, groups+"/add-user", map[string]any{"context": "bb-team", "itemName": "user5"}, http.StatusOK)
		send(t, "POST", admin, groups+"/add-users", map[string]any{"group": "bb-team", "users": []string{"user4", "user5"}}, http.StatusOK)
		memberNames := func(path string) []any {
			return field(page(t, get(t, admin, path, http.StatusOK), "detailed-user", "lastAuthenticationTimestamp"), "name")
		}
		assert.Equal(t, []any{"user4", "user5"}, memberNames(groups+"/more-members?context=bb-team"))
		assert.Equal(t, []any{"user5"}, memberNames(groups+"/more-members?context=bb-team&filter=5"))
		assert.NotContains(t, memberNames(groups+"/more-non-members?context=bb-team&filter=user"), "user5")
		assert.Contains(t, memberNames(groups+"/more-non-members?context=bb-team&filter=user"), "user2")
		groupNames := func(path string) []any {
			return field(page(t, get(t, admin, path, http.StatusOK), "detailed-group"), "name")
		}
		assert.Equal(t, []any{"bb-team"}, groupNames("/rest/api/1.0/admin/users/more-members?context=user5"))
		assert.NotContains(t, groupNames("/rest/api/1.0/admin/users/more-non-members?context=user5"), "bb-team")
		assert.Empty(t, groupNames(groups+"?start=99999999999999"))

		// a missing or empty group or user name changes nothing (an empty name used to select the first group)
		memberships := unittest.GetCount(t, &organization.UserGroupUser{})
		groupCount := unittest.GetCount(t, &organization.UserGroup{})
		for _, c := range []struct {
			method, path string
			body         any
		}{
			{"DELETE", groups, nil},
			{"DELETE", groups + "?name=", nil},
			{"DELETE", groups + "?name=%20", nil},
			{"POST", groups + "/remove-user", map[string]any{"context": "", "itemName": "user5"}},
			{"POST", groups + "/remove-user", map[string]any{"context": "bb-team", "itemName": ""}},
			{"POST", "/rest/api/1.0/admin/users/remove-group", map[string]any{"context": "user5", "itemName": ""}},
			{"POST", "/rest/api/1.0/admin/users/remove-group", map[string]any{"itemName": "bb-team"}},
			{"GET", groups + "/more-members?context=", nil},
			{"GET", groups + "/more-non-members", nil},
			{"GET", "/rest/api/1.0/admin/users/more-members?context=", nil},
		} {
			send(t, c.method, admin, c.path, c.body, http.StatusNotFound)
		}
		// adds drop empty names, so naming no group or no user is a bad request
		for _, c := range []struct {
			path string
			body any
		}{
			{groups + "/add-user", map[string]any{"itemName": "user2"}},
			{groups + "/add-user", map[string]any{"context": " ", "itemName": "user2"}},
			{groups + "/add-user", map[string]any{"context": "bb-team", "itemName": ""}},
			{groups + "/add-users", map[string]any{"group": "", "users": []string{"user2"}}},
			{"/rest/api/1.0/admin/users/add-group", map[string]any{"context": "user2", "itemName": ""}},
			{"/rest/api/1.0/admin/users/add-group", map[string]any{"context": "", "itemName": "bb-team"}},
		} {
			send(t, "POST", admin, c.path, c.body, http.StatusBadRequest)
		}
		// empty names in a list are dropped; a list of nothing but empty names names nobody
		send(t, "POST", admin, "/rest/api/1.0/admin/users/add-groups", map[string]any{"user": "user2", "groups": []string{"", " "}}, http.StatusBadRequest)
		send(t, "POST", admin, groups+"/add-users", map[string]any{"group": "bb-team", "users": []string{"", " "}}, http.StatusBadRequest)
		assert.Equal(t, memberships, unittest.GetCount(t, &organization.UserGroupUser{}))
		assert.Equal(t, groupCount, unittest.GetCount(t, &organization.UserGroup{}))

		// a bulk add that holds an existing member adds the others (one transaction, members skipped)
		send(t, "POST", admin, groups+"?name=bb-two", nil, http.StatusOK)
		send(t, "POST", admin, "/rest/api/1.0/admin/users/add-groups", map[string]any{"user": "user5", "groups": []string{"bb-team", "", "bb-two"}}, http.StatusOK)
		assert.Equal(t, []any{"bb-team", "bb-two"}, groupNames("/rest/api/1.0/admin/users/more-members?context=user5"))
		// a missing name anywhere in a list adds nobody
		send(t, "POST", admin, "/rest/api/1.0/admin/users/add-groups", map[string]any{"user": "user4", "groups": []string{"bb-two", "nope"}}, http.StatusNotFound)
		assert.Equal(t, []any{"bb-team"}, groupNames("/rest/api/1.0/admin/users/more-members?context=user4"))
		send(t, "DELETE", admin, groups+"?name=bb-two", nil, http.StatusOK)

		send(t, "POST", admin, groups+"/remove-user", map[string]any{"context": "bb-team", "itemName": "user4"}, http.StatusOK)
		send(t, "POST", admin, groups+"/remove-user", map[string]any{"context": "bb-team", "itemName": "user4"}, http.StatusNotFound)
		send(t, "POST", admin, "/rest/api/1.0/admin/users/remove-group", map[string]any{"context": "user5", "itemName": "bb-team"}, http.StatusOK)
		send(t, "POST", admin, "/rest/api/1.0/admin/users/add-group", map[string]any{"context": "user4", "itemName": "bb-team"}, http.StatusOK)
		send(t, "POST", admin, "/rest/api/1.0/admin/users/add-groups", map[string]any{"user": "user2", "groups": []string{"bb-team"}}, http.StatusOK)
		assert.Equal(t, []any{"user2", "user4"}, memberNames(groups+"/more-members?context=bb-team"))
		_, exception := errorOf(t, send(t, "POST", admin, groups+"/add-user", map[string]any{"context": "bb-team", "itemName": "nobody"}, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.user.NoSuchUserException", exception)
		_, exception = errorOf(t, send(t, "POST", admin, groups+"/add-user", map[string]any{"context": "nope", "itemName": "user5"}, http.StatusNotFound))
		assert.Equal(t, "com.atlassian.bitbucket.user.NoSuchGroupException", exception)
		send(t, "POST", admin, groups+"/add-users", map[string]any{"group": "bb-team", "users": []string{}}, http.StatusBadRequest)
		get(t, admin, groups+"/more-members?context=nope", http.StatusNotFound)
		get(t, admin, "/rest/api/1.0/admin/users/more-members?context=org3", http.StatusNotFound)

		v = send(t, "DELETE", admin, groups+"?name=bb-team", nil, http.StatusOK)
		assert.Equal(t, "bb-team", v["name"])
		unittest.AssertNotExistsBean(t, &organization.UserGroup{LowerName: "bb-team"})
		send(t, "DELETE", admin, groups+"?name=bb-team", nil, http.StatusNotFound)

		// creating, changing and deleting users is the native admin API's
		for _, method := range []string{"POST", "PUT", "DELETE"} {
			message, _ := errorOf(t, send(t, method, admin, "/rest/api/1.0/admin/users?name=x", nil, http.StatusNotFound))
			assert.Contains(t, message, "not supported by gitdepo")
		}
		message, _ := errorOf(t, send(t, "PUT", admin, "/rest/api/1.0/admin/users/credentials", nil, http.StatusNotFound))
		assert.Contains(t, message, "not supported by gitdepo")
	})

	t.Run("not supported", func(t *testing.T) {
		for _, path := range []string{"/rest/api/1.0/projects/PLAT/repos/repo3/forks", "/rest/branch-utils/1.0/projects/PLAT/repos/repo3/branches/info/" + head.ID.String(), "/rest/api/1.0/dashboard/pull-requests"} {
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
