// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"bytes"
	"encoding/base64"
	"encoding/gob"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.org/models"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/cache"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/json"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/util"
	"forgejo.org/services/gitpods"
	org_service "forgejo.org/services/org"
	repo_service "forgejo.org/services/repository"
	files_service "forgejo.org/services/repository/files"

	"github.com/PuerkitoBio/goquery"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The main instance's own heavy git work for a repository in a project runs in the project's Git pod (here an
// in-process `git-pod` handler): archive builds and raw diffs and patches give the same bytes as git run here, and a
// request the main instance refuses never reaches the pod.
func TestGitPodOps(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		group, err := repo_model.CreateRepoGroup(ctx, org3, "opspod", "")
		require.NoError(t, err)
		repo, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
			Name: "api", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID, IsPrivate: true,
		})
		require.NoError(t, err)
		share := repo.StorageShare
		require.True(t, strings.HasPrefix(share, "p-"), share)

		defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
		defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("t", 32))()
		var mu sync.Mutex
		var ops []string
		var counts int // views asked with the number of commits
		handler := gitpod.Handler(share, nil)
		inPod := func(serve func()) { serve() } // replaced to give the pod a repository the main instance doesn't have
		pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/op" {
				v, _ := url.ParseQuery(r.Header.Get("Gitdepo-Op"))
				mu.Lock()
				ops = append(ops, v.Get("op")+" "+v.Get("format")+v.Get("type"))
				if v.Get("count") == "1" {
					counts++
				}
				mu.Unlock()
			}
			inPod(func() { handler.ServeHTTP(w, r) })
		}))
		defer pod.Close()
		defer test.MockVariableValue(&gitpod.Address, func(string) string { return pod.URL })()
		takeOps := func() []string {
			mu.Lock()
			defer mu.Unlock()
			got := ops
			ops = nil
			return got
		}
		_, err = repo_model.SetGitPodShares(ctx, map[string]string{share: repo_model.GitPodReady})
		require.NoError(t, err)

		gitRepo, err := gitrepo.OpenRepository(ctx, repo)
		require.NoError(t, err)
		defer gitRepo.Close()
		sha, err := gitRepo.GetBranchCommitID("main")
		require.NoError(t, err)
		local := func(f func(*bytes.Buffer) error) []byte {
			var b bytes.Buffer
			require.NoError(t, f(&b))
			return b.Bytes()
		}

		session := loginUser(t, user2.Name)
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadRepository)
		apiRepo := "/api/v1/repos/" + org3.Name + "/opspod/api/-"
		webRepo := "/" + org3.Name + "/opspod/api"

		t.Run("permission denied makes no pod call", func(t *testing.T) {
			takeOps()
			MakeRequest(t, NewRequest(t, "GET", webRepo+"/archive/main.zip"), http.StatusNotFound)
			MakeRequest(t, NewRequest(t, "GET", webRepo+"/commit/"+sha+".diff"), http.StatusNotFound)
			MakeRequest(t, NewRequest(t, "GET", apiRepo+"/archive/main.tar.gz"), http.StatusNotFound)
			MakeRequest(t, NewRequest(t, "GET", apiRepo+"/git/commits/"+sha+".patch"), http.StatusNotFound)
			assert.Empty(t, takeOps())

			// a member who reads only the issues gets past the repository lookup, then the route refuses them
			issues := &organization.Team{OrgID: org3.ID, Name: "opspod-issues", AccessMode: perm.AccessModeRead, Units: []*organization.TeamUnit{
				{OrgID: org3.ID, Type: unit.TypeIssues, AccessMode: perm.AccessModeRead},
			}}
			require.NoError(t, models.NewTeam(ctx, issues))
			require.NoError(t, models.AddTeamMemberByCooptation(ctx, issues, 5, user2.ID))
			require.NoError(t, org_service.TeamAddRepository(ctx, issues, repo))
			reader := loginUser(t, "user5")
			reader.MakeRequest(t, NewRequest(t, "GET", webRepo+"/issues"), http.StatusOK)
			// which reads what every page of a repository shows, and the issue templates: no code
			assert.Equal(t, []string{"paths ", "paths "}, takeOps())
			readerToken := getTokenForLoggedInUser(t, reader, auth_model.AccessTokenScopeReadRepository)
			reader.MakeRequest(t, NewRequest(t, "GET", webRepo+"/archive/main.zip"), http.StatusNotFound)
			reader.MakeRequest(t, NewRequest(t, "GET", webRepo+"/commit/"+sha+".diff"), http.StatusNotFound)
			MakeRequest(t, NewRequest(t, "GET", apiRepo+"/archive/main.tar.gz").AddTokenAuth(readerToken), http.StatusForbidden)
			MakeRequest(t, NewRequest(t, "GET", apiRepo+"/git/commits/"+sha+".patch").AddTokenAuth(readerToken), http.StatusForbidden)
			assert.Empty(t, takeOps())
		})

		t.Run("archives", func(t *testing.T) {
			for _, c := range []struct {
				ext  string
				want []byte
			}{
				{"zip", local(func(b *bytes.Buffer) error {
					return gitRepo.CreateArchive(ctx, git.ZIP, b, setting.Repository.PrefixArchiveFiles, sha)
				})},
				{"tar.gz", local(func(b *bytes.Buffer) error {
					return gitRepo.CreateArchive(ctx, git.TARGZ, b, setting.Repository.PrefixArchiveFiles, sha)
				})},
				{"bundle", local(func(b *bytes.Buffer) error { return gitRepo.CreateBundle(ctx, sha, b) })},
			} {
				resp := MakeRequest(t, NewRequest(t, "GET", apiRepo+"/archive/main."+c.ext).AddTokenAuth(token), http.StatusOK)
				assert.Equal(t, c.want, resp.Body.Bytes(), c.ext)
			}
			assert.Equal(t, []string{"archive zip", "archive tar.gz", "bundle "}, takeOps())
		})

		t.Run("raw diff and patch", func(t *testing.T) {
			for _, diffType := range []git.RawDiffType{git.RawDiffNormal, git.RawDiffPatch} {
				want := local(func(b *bytes.Buffer) error { return git.GetRawDiff(gitRepo, sha, diffType, b) })
				resp := session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/commit/"+sha+"."+string(diffType)), http.StatusOK)
				assert.Equal(t, want, resp.Body.Bytes(), "web %s", diffType)
				resp = MakeRequest(t, NewRequest(t, "GET", apiRepo+"/git/commits/"+sha+"."+string(diffType)).AddTokenAuth(token), http.StatusOK)
				assert.Equal(t, want, resp.Body.Bytes(), "API %s", diffType)
			}
			assert.Equal(t, []string{"raw-diff diff", "raw-diff diff", "raw-diff patch", "raw-diff patch"}, takeOps())
			session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/commit/"+strings.Repeat("f", 40)+".diff"), http.StatusNotFound)
			assert.Len(t, takeOps(), 1)
		})

		t.Run("pull request diff and patch", func(t *testing.T) {
			writeToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteIssue)
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/contents/b.txt", &api.CreateFileOptions{
				FileOptions:   api.FileOptions{NewBranchName: "feature", Message: "b"},
				ContentBase64: base64.StdEncoding.EncodeToString([]byte("b\n")),
			}).AddTokenAuth(writeToken), http.StatusCreated)
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/pulls", &api.CreatePullRequestOption{
				Head: "feature", Base: "main", Title: "feature",
			}).AddTokenAuth(writeToken), http.StatusCreated)
			pull := &api.PullRequest{}
			DecodeJSON(t, resp, pull)
			pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: repo.ID, Index: pull.Index})
			takeOps()
			for _, ext := range []string{"diff", "patch"} {
				want := local(func(b *bytes.Buffer) error {
					return gitRepo.GetDiffOrPatch(pr.MergeBase, pr.GetGitRefName(), b, ext == "patch", false)
				})
				link := fmt.Sprintf("/pulls/%d.%s", pull.Index, ext)
				resp := session.MakeRequest(t, NewRequest(t, "GET", webRepo+link), http.StatusOK)
				assert.Equal(t, want, resp.Body.Bytes(), "web %s", ext)
				resp = MakeRequest(t, NewRequest(t, "GET", apiRepo+link).AddTokenAuth(token), http.StatusOK)
				assert.Equal(t, want, resp.Body.Bytes(), "API %s", ext)
			}
			assert.Equal(t, []string{"pull-diff diff", "pull-diff diff", "pull-diff patch", "pull-diff patch"}, takeOps())
		})

		t.Run("wiki raw diff", func(t *testing.T) {
			writeToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/wiki/new", &api.CreateWikiPageOptions{
				Title: "Home", ContentBase64: base64.StdEncoding.EncodeToString([]byte("wiki\n")),
			}).AddTokenAuth(writeToken), http.StatusCreated)
			wikiRepo, err := gitrepo.OpenWikiRepository(ctx, repo)
			require.NoError(t, err)
			defer wikiRepo.Close()
			wikiSHA, err := wikiRepo.GetBranchCommitID(repo.GetWikiBranchName())
			require.NoError(t, err)
			takeOps()
			want := local(func(b *bytes.Buffer) error { return git.GetRawDiff(wikiRepo, wikiSHA, git.RawDiffNormal, b) })
			resp := session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/wiki/commit/"+wikiSHA+".diff"), http.StatusOK)
			assert.Equal(t, want, resp.Body.Bytes())
			assert.Equal(t, []string{"raw-diff diff"}, takeOps(), "the wiki's folder on the pod")
		})

		t.Run("anonymous requests never wake the pods", func(t *testing.T) {
			public, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
				Name: "web", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID,
			})
			require.NoError(t, err)
			require.Equal(t, share, public.StorageShare)
			kube := &scaleKube{}
			defer test.MockVariableValue(&gitpods.Kube, gitpods.Client(kube))()
			_, err = repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
			require.NoError(t, err)
			defer func() {
				_, err := repo_model.SetGitPodShares(ctx, map[string]string{share: repo_model.GitPodReady})
				require.NoError(t, err)
			}()
			publicAPI := "/api/v1/repos/" + org3.Name + "/opspod/web/-"
			takeOps()
			MakeRequest(t, NewRequest(t, "GET", publicAPI+"/archive/main.zip"), http.StatusOK)
			MakeRequest(t, NewRequest(t, "GET", "/"+org3.Name+"/opspod/web/archive/main.tar.gz"), http.StatusOK)
			assert.Empty(t, kube.scaled(), "not woken")
			assert.Empty(t, takeOps(), "built in the main instance")

			MakeRequest(t, NewRequest(t, "GET", publicAPI+"/archive/main.bundle").AddTokenAuth(token), http.StatusOK)
			assert.Equal(t, []string{gitpod.ServiceName(share) + "=1"}, kube.scaled(), "a signed-in user's build wakes them")
			assert.Equal(t, []string{"bundle "}, takeOps())
		})

		t.Run("raw files", func(t *testing.T) {
			// names git could take for an option or a pattern, and an LFS pointer without its object
			names := []string{"dir/a b.txt", "--output=x", ":(glob)*", "[a].txt", "big.bin"}
			writeToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
			for _, name := range names {
				content := "content of " + name + "\n"
				if name == "big.bin" {
					content = strings.Repeat(content, 100000)
				}
				MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/contents/"+url.PathEscape(name), &api.CreateFileOptions{
					FileOptions:   api.FileOptions{NewBranchName: "", BranchName: "main", Message: name},
					ContentBase64: base64.StdEncoding.EncodeToString([]byte(content)),
				}).AddTokenAuth(writeToken), http.StatusCreated)
			}
			type answer struct {
				status                     int
				body                       string
				etag, modified, objectType string
			}
			get := func(link, etag string) answer {
				req := NewRequest(t, "GET", link).AddTokenAuth(token)
				if strings.HasPrefix(link, webRepo) {
					req = NewRequest(t, "GET", link)
				}
				if etag != "" {
					req.SetHeader("If-None-Match", etag)
				}
				var resp *httptest.ResponseRecorder
				if strings.HasPrefix(link, webRepo) {
					resp = session.MakeRequest(t, req, NoExpectedStatus)
				} else {
					resp = MakeRequest(t, req, NoExpectedStatus)
				}
				a := answer{resp.Code, resp.Body.String(), resp.Header().Get("Etag"), resp.Header().Get("Last-Modified"), resp.Header().Get("X-Gitea-Object-Type")}
				if a.status == http.StatusNotFound {
					a.body = "" // the page
				}
				return a
			}
			noCache := func() { require.NoError(t, cache.GetCache().Flush()) }
			takeOps()

			for _, name := range append(names, "none.txt", "dir") {
				for _, prefix := range []string{webRepo + "/raw/branch/main/", webRepo + "/media/branch/main/", apiRepo + "/raw/", apiRepo + "/media/"} {
					link := prefix + util.PathEscapeSegments(name)
					noCache()
					restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
					want := get(link, "")
					restore()
					require.Empty(t, takeOps())
					found := name != "none.txt" && name != "dir"
					assert.Equal(t, found, want.status == http.StatusOK, "%s: %d", link, want.status)

					assert.Equal(t, want, get(link, ""), link)
					ops := []string{"file "}
					if strings.HasPrefix(link, webRepo) {
						// a page of the web reads the settings files of the default branch too, which a push keeps
						ops = []string{"paths ", "file "}
					}
					assert.Equal(t, ops, takeOps(), "one call to the pod for the file: %s", link)
					if found {
						assert.Equal(t, want, get(link, ""), "details from the cache: %s", link)
						assert.Equal(t, []string{"blob "}, takeOps(), link)
						assert.Equal(t, http.StatusNotModified, get(link, want.etag).status, link)
						if ops := takeOps(); !strings.HasPrefix(link, apiRepo+"/media/") { // which first looks for an LFS pointer
							assert.Empty(t, ops, "the client has it: %s", link)
						}
					}

					// no pod that answers, with and without the cache, and one that breaks off: never a wrong file
					restore = test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })
					assert.Equal(t, want, get(link, ""), "pod down: %s", link)
					noCache()
					assert.Equal(t, want, get(link, ""), "pod down, no cache: %s", link)
					restore()
				}
			}

			// a pod that dies in the middle of a file: the answer ends early, short of its Content-Length
			dying := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handler.ServeHTTP(&dyingWriter{ResponseWriter: w, left: 100000}, r)
			}))
			defer dying.Close()
			defer test.MockVariableValue(&gitpod.Address, func(string) string { return dying.URL })()
			noCache()
			req, err := http.NewRequest("GET", u.JoinPath(apiRepo, "raw", "big.bin").String(), nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "token "+token)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			_, err = io.Copy(io.Discard, resp.Body)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
		})

		t.Run("folder pages", func(t *testing.T) {
			writeToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
			for name, content := range map[string]string{
				"CITATION.cff":         "cff-version: 1.2.0\n",
				"pages/README.md":      "# Pages\n\n" + strings.Repeat("A line of the README of this folder.\n\n", 8000),
				"pages/one/two/x.txt":  "x\n",
				"pages/--output=x":     "not an option\n",
				"pages/:(glob)*/y.txt": "y\n",
			} {
				MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/contents/"+util.PathEscapeSegments(name), &api.CreateFileOptions{
					FileOptions:   api.FileOptions{BranchName: "main", Message: name},
					ContentBase64: base64.StdEncoding.EncodeToString([]byte(content)),
				}).AddTokenAuth(writeToken), http.StatusCreated)
			}
			head, err := gitRepo.GetBranchCommitID("main")
			require.NoError(t, err)

			// a commit with names that aren't UTF-8 (Latin-1), which git allows, and one with files of every kind a
			// file's page knows
			index := filepath.Join(t.TempDir(), "index")
			plumb := func(stdin string, args ...string) string {
				cmd := exec.Command("git", args...)
				cmd.Dir = gitRepo.Path
				cmd.Stdin = strings.NewReader(stdin)
				cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index, "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
					"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
				out, err := cmd.Output()
				require.NoError(t, err, args)
				return strings.TrimSpace(string(out))
			}
			blob := plumb("not UTF-8\n", "hash-object", "-w", "--stdin")
			inner := plumb("100644 blob "+blob+"\tx.txt\n", "mktree")
			tree := plumb("100644 blob "+blob+"\tcaf\xe9.txt\n040000 tree "+inner+"\td\xe9p\n", "mktree")
			latin := plumb("Latin-1 names\n", "commit-tree", tree)

			plumb("", "read-tree", head)
			for _, f := range []struct{ mode, name, content string }{
				{"100644", "CODEOWNERS", "*.go @nobody-there\nno owner here\n"},
				{"100644", ".editorconfig", "root = true\n[*]\nindent_style = tabs-and-spaces\n"},
				{"100644", ".forgejo/workflows/bad.yaml", "on: push\njobs:\n  one:\n    steps: 1\n"},
				{"100644", ".forgejo/FUNDING.yaml", "nobody_knows_this: x\n"},
				{"100644", ".forgejo/issue_template/config.yaml", "contact_links:\n  - name: no url\n"},
				{"100644", ".gitattributes", "big.txt linguist-generated linguist-language=go\n"},
				{"100644", "big.txt", "package big\n" + strings.Repeat("// a line of a big file\n", 8000)},
				{"100644", "big.md", "# Big\n\n" + strings.Repeat("A line of a big page.\n\n", 8000)},
				{"100755", "run.sh", "#!/bin/sh\necho run\n"},
				{"100644", "image.png", "\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", 2000)},
				{"120000", "link", "pages/one"},
				{"120000", "nowhere", "gone"},
			} {
				plumb("", "update-index", "--add", "--cacheinfo", f.mode+","+plumb(f.content, "hash-object", "-w", "--stdin")+","+f.name)
			}
			files := plumb("files\n", "commit-tree", plumb("", "write-tree"), "-p", head)

			// what a page shows of the folder: its status, the list with the last commits, the README and the link to cite
			get := func(link string) string {
				resp := session.MakeRequest(t, NewRequest(t, "GET", webRepo+link), NoExpectedStatus)
				if resp.Code != http.StatusOK {
					return fmt.Sprint(resp.Code, resp.Header().Get("Location"))
				}
				doc := NewHTMLParser(t, resp.Body)
				var page strings.Builder
				for _, part := range []string{"#repo-files-table", ".non-diff-file-content", ".citation-link"} {
					doc.Find(part).Each(func(_ int, s *goquery.Selection) {
						html, err := goquery.OuterHtml(s)
						require.NoError(t, err)
						page.WriteString(html)
					})
				}
				require.NotZero(t, page.Len(), link)
				return page.String()
			}
			noCache := func() { require.NoError(t, cache.GetCache().Flush()) }
			dying := func(after int) func() {
				pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					handler.ServeHTTP(&dyingWriter{ResponseWriter: w, left: after}, r)
				}))
				restore := test.MockVariableValue(&gitpod.Address, func(string) string { return pod.URL })
				return func() { restore(); pod.Close() }
			}
			takeOps()

			filePages := map[string]string{ // what the page of each file must show
				"CODEOWNERS":                          "no owner here",
				".editorconfig":                       "tabs-and-spaces",
				".forgejo/workflows/bad.yaml":         "steps",
				".forgejo/FUNDING.yaml":               "nobody_knows_this",
				".forgejo/issue_template/config.yaml": "is missing url key",
				"big.txt":                             "a line of a big file",
				"big.txt?display=source":              `<span class="c1">// a line of a big file</span>`, // highlighted as Go, by its attribute
				"big.md":                              "A line of a big page.",
				"big.md?display=source":               "A line of a big page.",
				"run.sh":                              "echo",
				"image.png":                           "image.png",
				"link":                                "/src/commit/" + files + "/pages/one",
				"nowhere":                             "gone",
			}
			links := map[string]bool{ // whether the page has content after its view: a README, or a file
				"":                               true, // the home page
				"/src/branch/main/pages":         true,
				"/src/commit/" + head + "/pages": true,
				"/src/branch/main/pages/one":     false,
				"/src/commit/" + latin:           false,
				"/src/branch/main/pages/" + url.PathEscape(":(glob)*"): false,
				"/lastcommit/" + head + "/pages":                       true,
				"/lastcommit/" + head + "/":                            true,
				"/src/branch/main/pages/--output=x":                    true, // a file: its page
				"/src/commit/" + latin + "/caf%E9.txt":                 true,
				"/src/branch/main/pages/none":                          false,
				"/lastcommit/" + head + "/pages/none":                  false,
				"/lastcommit/" + head + "/pages/--output=x":            false,
			}
			for name := range filePages {
				links["/src/commit/"+files+"/"+name] = true
			}
			for link, content := range links {
				noCache()
				restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
				want := get(link)
				restore()
				require.Empty(t, takeOps())
				lastCommit := strings.HasPrefix(link, "/lastcommit/")
				missing := strings.Contains(link, "none") || lastCommit && strings.Contains(link, "output")
				file := !missing && !lastCommit && content && link != "" && !strings.HasSuffix(link, "/pages")
				switch {
				case file:
					assert.Contains(t, want, "file-view", link)
					assert.Contains(t, want, "latest-commit", link)
					if _, name, ok := strings.Cut(link, files+"/"); ok {
						assert.Contains(t, want, filePages[name], link)
					}
				case !missing:
					assert.Contains(t, want, "repo-files-table", link)
					assert.NotContains(t, want, "notready", "every last commit found in time: %s", link)
					if content && !lastCommit {
						assert.Contains(t, want, `id="readme"`, link)
					}
				}

				assert.Equal(t, want, get(link), link)
				// and one for the settings files of the default branch, which a push keeps: the cache is empty here
				assert.Equal(t, []string{"paths ", "view "}, takeOps(), "one call to the pod for the page: %s", link)
				if !missing {
					assert.Equal(t, want, get(link), "the view from the cache: %s", link)
					var ops []string
					if content && !lastCommit {
						ops = []string{"blob "} // the content of a file or a README is never cached
					}
					assert.Equal(t, ops, takeOps(), link)
				}

				// no pod that answers, with and without the cache
				restore = test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })
				assert.Equal(t, want, get(link), "pod down: %s", link)
				noCache()
				assert.Equal(t, want, get(link), "pod down, no cache: %s", link)
				restore()

				// a pod that dies in the middle of the list, in the middle of the README, and in the README of a cached list
				for _, after := range []int{20, 600, 100000} {
					noCache()
					restore = dying(after)
					assert.Equal(t, want, get(link), "pod dies after %d bytes: %s", after, link)
					restore()
				}
				if file {
					// a pod of the version before file pages answers only that the path is a file
					noCache()
					var old bytes.Buffer
					require.NoError(t, gob.NewEncoder(&old).Encode(&git.View{Kind: git.ViewFile}))
					pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						fmt.Fprintf(w, "%d\n%s", old.Len(), old.Bytes())
					}))
					restore = test.MockVariableValue(&gitpod.Address, func(string) string { return pod.URL })
					assert.Equal(t, want, get(link), "pod of an older version: %s", link)
					restore()
					pod.Close()
					restore = test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })
					assert.Equal(t, want, get(link), "the older version's answer isn't kept: %s", link)
					restore()
				}
				get(link)
				restore = dying(100000)
				assert.Equal(t, want, get(link), "pod dies in the README of a cached list: %s", link)
				restore()
				takeOps()
			}

			// a file too large to show in full isn't checked: an error in its first part may not be one of the file
			for _, name := range []string{".forgejo/workflows/bad.yaml", ".forgejo/FUNDING.yaml", ".forgejo/issue_template/config.yaml"} {
				assert.Contains(t, get("/src/commit/"+files+"/"+name), "ui error message", name)
				restore := test.MockVariableValue(&setting.UI.MaxDisplayFileSize, 5)
				assert.NotContains(t, get("/src/commit/"+files+"/"+name), "ui error message", name)
				restore()
			}
			takeOps()

			// the links of names that aren't UTF-8 lead to their pages, also from the pod's answer
			for _, cached := range []bool{false, true} {
				if !cached {
					noCache()
				}
				page := get("/src/commit/" + latin)
				assert.Contains(t, page, "/src/commit/"+latin+"/caf%E9.txt", "cached: %v", cached)
				assert.Contains(t, page, "/src/commit/"+latin+"/d%E9p", "cached: %v", cached)
			}
			assert.Contains(t, get("/src/commit/"+latin+"/caf%E9.txt"), "not UTF-8")
			assert.Contains(t, get("/src/commit/"+latin+"/d%E9p"), "x.txt")
			takeOps()

			t.Run("file APIs", func(t *testing.T) {
				api := func(link string) string {
					resp := MakeRequest(t, NewRequest(t, "GET", apiRepo+link).AddTokenAuth(token), NoExpectedStatus)
					return fmt.Sprintf("%d %s", resp.Code, resp.Body.String())
				}
				commit, err := gitRepo.GetCommit(files)
				require.NoError(t, err)
				blob, err := commit.GetBlobByPath("big.txt")
				require.NoError(t, err)
				none := strings.Repeat("f", 40)
				for link, op := range map[string]string{ // with the one operation of each
					"/contents?ref=" + files:                        "view ",
					"/contents/pages?ref=" + files:                  "view ",
					"/contents/big.txt?ref=" + files:                "view ",
					"/contents/image.png?ref=" + files:              "view ",
					"/contents/link?ref=" + files:                   "view ",
					"/contents/nowhere?ref=" + files:                "view ",
					"/contents/pages/--output=x":                    "view ",
					"/contents/none.txt":                            "view ",
					"/git/blobs/" + blob.ID.String():                "blob ",
					"/git/blobs/" + none:                            "blob ",
					"/git/trees/" + files:                           "tree ",
					"/git/trees/" + commit.Tree.ID.String():         "tree ",
					"/git/trees/main?recursive=true":                "tree ",
					"/git/trees/main?recursive=1&per_page=3&page=2": "tree ",
					// pages past the end of a tree, also where the number of entries to skip doesn't fit an int
					"/git/trees/main?per_page=3&page=3074457345618258603": "tree ",
					"/git/trees/main?per_page=3&page=6148914691236517206": "tree ",
					"/git/trees/main?per_page=3&page=9223372036854775807": "tree ",
					"/git/trees/" + none:    "tree ", // no such object: a full ID is taken as it is
					"/raw/pages/--output=x": "file ",
				} {
					noCache()
					restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
					want := api(link)
					restore()
					require.Empty(t, takeOps())
					if !strings.Contains(link, "none") && !strings.Contains(link, none) {
						require.True(t, strings.HasPrefix(want, "200 "), "%s: %s", link, want)
					}

					assert.Equal(t, want, api(link), link)
					var ops []string
					if op != "" {
						ops = []string{op}
					}
					assert.Equal(t, ops, takeOps(), "one call to the pod: %s", link)

					restore = test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })
					assert.Equal(t, want, api(link), "pod down: %s", link)
					noCache()
					assert.Equal(t, want, api(link), "pod down, no cache: %s", link)
					restore()

					if op != "file " { // a raw file that breaks off is cut short, as the raw files test shows
						for _, after := range []int{1, 20, 600, 100000} {
							noCache()
							restore = dying(after)
							assert.Equal(t, want, api(link), "pod dies after %d bytes: %s", after, link)
							restore()
						}
					}

					// a pod of a version that doesn't know the operation refuses it
					noCache()
					older := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						http.Error(w, "bad request", http.StatusBadRequest)
					}))
					restore = test.MockVariableValue(&gitpod.Address, func(string) string { return older.URL })
					assert.Equal(t, want, api(link), "pod of an older version: %s", link)
					restore()
					older.Close()
					takeOps()
				}

				list := api("/contents/pages?ref=" + files)
				assert.Less(t, strings.Index(list, `"name":"--output=x"`), strings.Index(list, `"name":"README.md"`), "in git's order")
				assert.Contains(t, api("/contents/link?ref="+files), `"target":"pages/one"`)
			})

			t.Run("Bitbucket browse API", func(t *testing.T) {
				base := "/rest/api/1.0/projects/" + org3.Name + "~opspod/repos/api"
				rest := func(link string) string {
					resp := MakeRequest(t, NewRequest(t, "GET", base+link).AddTokenAuth(token), NoExpectedStatus)
					return fmt.Sprintf("%d %s", resp.Code, resp.Body.String())
				}
				takeOps()
				for _, link := range []string{
					"/browse?at=" + files,
					"/browse/pages?at=" + files + "&limit=2&start=1",
					"/browse?limit=3",
					"/browse?limit=3&start=3",
					"/browse?limit=1000&start=2",
					"/browse?start=9223372036854775807",
					"/browse/big.txt?at=" + files + "&start=9223372036854775807",
					"/browse/pages?type=true",
					"/browse/big.txt?at=" + files + "&type=true",
					"/browse/big.txt?at=" + files + "&size=true",
					"/browse/big.txt?at=" + files + "&limit=3&start=2",
					"/browse/big.txt?at=" + files,
					"/browse/image.png?at=" + files,
					"/browse/link?at=" + files,
					"/browse/pages/--output=x",
					"/browse/none.txt",
					"/browse/pages/README.md/x",
					"/files?at=" + files,
					"/files/pages?limit=2&start=1",
					"/files/big.txt?at=" + files,
					"/raw/big.txt?at=" + files,
					"/raw/pages/--output=x",
					"/raw/pages",
				} {
					noCache()
					restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
					want := rest(link)
					restore()
					require.Empty(t, takeOps())
					if !strings.Contains(link, "none") && !strings.HasSuffix(link, "/x") && link != "/raw/pages" && !strings.HasPrefix(link, "/files/big.txt") {
						require.True(t, strings.HasPrefix(want, "200 "), "%s: %s", link, want)
					}

					assert.Equal(t, want, rest(link), link)
					assert.Equal(t, []string{"tree "}, takeOps(), "one call to the pod: %s", link)

					restore = test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })
					assert.Equal(t, want, rest(link), "pod down: %s", link)
					restore()
					for _, after := range []int{1, 20, 600, 100000} {
						restore = dying(after)
						assert.Equal(t, want, rest(link), "pod dies after %d bytes: %s", after, link)
						restore()
					}
					older := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						http.Error(w, "bad request", http.StatusBadRequest)
					}))
					restore = test.MockVariableValue(&gitpod.Address, func(string) string { return older.URL })
					assert.Equal(t, want, rest(link), "pod of an older version: %s", link)
					restore()
					older.Close()
					takeOps()
				}
				assert.Contains(t, rest("/browse/pages?at="+files), `"toString":"one"`)
				root := rest("/browse")
				assert.Less(t, strings.Index(root, `"toString":"pages"`), strings.Index(root, `"toString":"CITATION.cff"`), "directories first")
				assert.Contains(t, rest("/files/pages?at="+files), `"one/two/x.txt"`)
				takeOps()

				// without a right to the code, nothing is asked of the pod
				MakeRequest(t, NewRequest(t, "GET", base+"/browse"), http.StatusNotFound)
				reader := getTokenForLoggedInUser(t, loginUser(t, "user5"), auth_model.AccessTokenScopeReadRepository)
				for _, link := range []string{"/browse", "/files", "/raw/pages/--output=x"} {
					MakeRequest(t, NewRequest(t, "GET", base+link).AddTokenAuth(reader), http.StatusForbidden) // a member who reads only the issues
				}
				assert.Empty(t, takeOps())
			})

			t.Run("permissions before the pod and the cache", func(t *testing.T) {
				get("/src/branch/main/pages") // in the cache
				takeOps()
				reader := loginUser(t, "user5")
				for _, link := range []string{"", "/src/branch/main/pages", "/lastcommit/" + head + "/pages"} {
					MakeRequest(t, NewRequest(t, "GET", webRepo+link), http.StatusNotFound)
					// a member who reads only the issues is sent there, or refused
					resp := reader.MakeRequest(t, NewRequest(t, "GET", webRepo+link), NoExpectedStatus)
					assert.Contains(t, []int{http.StatusSeeOther, http.StatusNotFound}, resp.Code, link)
				}
				assert.Empty(t, takeOps())
			})

			t.Run("a push keeps the view of the root of a big repository", func(t *testing.T) {
				defer test.MockVariableValue(&setting.CacheService.LastCommit.CommitsCount, 1)()
				// as in an installation, whose cache keeps the number of commits a push counts: the home page then asks
				// nobody for it (the test ini keeps nothing, and the page would ask for the view again, with the number)
				defer test.MockVariableValue(&setting.CacheService.TTL, time.Hour)()
				noCache()
				takeOps()
				MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/contents/pushed.txt", &api.CreateFileOptions{
					FileOptions:   api.FileOptions{BranchName: "main", Message: "pushed"},
					ContentBase64: base64.StdEncoding.EncodeToString([]byte("pushed\n")),
				}).AddTokenAuth(writeToken), http.StatusCreated)
				assert.Contains(t, takeOps(), "view ")
				assert.Contains(t, get(""), "pushed.txt")
				assert.Equal(t, []string{"blob "}, takeOps(), "the list was kept at the push, in any language")
			})

			t.Run("a view never wakes the pods", func(t *testing.T) {
				kube := &scaleKube{}
				defer test.MockVariableValue(&gitpods.Kube, gitpods.Client(kube))()
				_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
				require.NoError(t, err)
				defer func() { // SetGitPodShares leaves a share that is scaled to zero as it is
					_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodReady, repo_model.GitPodScaledToZero)
					require.NoError(t, err)
				}()
				noCache()
				assert.Contains(t, get("/src/branch/main/pages"), "A line of the README")
				assert.Empty(t, kube.scaled(), "not woken")
				assert.Empty(t, takeOps(), "read in the main instance")
			})
		})

		t.Run("profile, rendered file, file list and previews", func(t *testing.T) {
			writeToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
			write := func(apiRepo, name, content string) {
				MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/contents/"+util.PathEscapeSegments(name), &api.CreateFileOptions{
					FileOptions:   api.FileOptions{BranchName: "main", Message: name},
					ContentBase64: base64.StdEncoding.EncodeToString([]byte(content)),
				}).AddTokenAuth(writeToken), http.StatusCreated)
			}
			// the profile repository of a user is on a share of its own, with a pod of its own
			profile, err := repo_service.CreateRepository(ctx, user2, user2, repo_service.CreateRepoOptions{Name: ".profile", Readme: "Default", AutoInit: true, DefaultBranch: "main"})
			require.NoError(t, err)
			require.NotEqual(t, share, profile.StorageShare)
			defer test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true, gitpod.ShareKind(profile.StorageShare): true})()
			profileHandler := gitpod.Handler(profile.StorageShare, nil)
			profilePod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/op" {
					v, _ := url.ParseQuery(r.Header.Get("Gitdepo-Op"))
					mu.Lock()
					ops = append(ops, v.Get("op")+" profile")
					mu.Unlock()
				}
				profileHandler.ServeHTTP(w, r)
			}))
			defer profilePod.Close()
			address := func(to string) func(string) string {
				return func(s string) string {
					if s == profile.StorageShare && to == "" {
						return profilePod.URL
					} else if to == "" {
						return pod.URL
					}
					return to
				}
			}
			defer test.MockVariableValue(&gitpod.Address, address(""))()
			_, err = repo_model.SetGitPodShares(ctx, map[string]string{share: repo_model.GitPodReady, profile.StorageShare: repo_model.GitPodReady})
			require.NoError(t, err)
			defer func() {
				_, err := repo_model.SetGitPodShares(ctx, map[string]string{share: repo_model.GitPodReady})
				require.NoError(t, err)
			}()

			write("/api/v1/repos/"+user2.Name+"/.profile", "README.en.md", "# Hello\n\nThe profile of the test, "+strings.Repeat("with many words ", 400)+"\n")
			write("/api/v1/repos/"+user2.Name+"/.profile", "docs/README.md", "never this one\n")
			lines := ""
			for i := 1; i <= 2000; i++ {
				lines += fmt.Sprintf("line %d of the sample\n", i)
			}
			for name, content := range map[string]string{
				".gitattributes":   "*.tpl linguist-language=Go\n",
				"code/sample.tpl":  "package sample\n\nfunc Sample() string {\n\treturn \"preview\"\n}\n",
				"code/long.txt":    lines,
				"docs/page.md":     "# Rendered\n\nA page of its own, " + strings.Repeat("with many words ", 400) + "\n",
				"vendor/x/skip.go": "package x\n",
				"code/--output=x":  "a name like an option\n",
			} {
				write(apiRepo, name, content)
			}
			head, err := gitRepo.GetBranchCommitID("main")
			require.NoError(t, err)

			markup := func(s *TestSession, text string) string {
				req := NewRequestWithJSON(t, "POST", webRepo+"/markup", &api.MarkupOption{Text: text, Mode: "comment", Context: webRepo})
				if s == nil {
					return fmt.Sprint(MakeRequest(t, req, NoExpectedStatus).Code)
				}
				resp := s.MakeRequest(t, req, NoExpectedStatus)
				return fmt.Sprint(resp.Code, resp.Body.String())
			}
			previewLink := func(commit, file, lines string) string {
				return setting.AppURL + org3.Name + "/opspod/api/src/commit/" + commit + "/" + file + "#" + lines
			}
			// what a reader gets who clicks "Show code" after a link
			preview := func(s *TestSession, link string) string {
				req := NewRequest(t, "GET", "/-/file-preview?link="+url.QueryEscape(link)+"&context="+url.QueryEscape(org3.Name+"/opspod/api"))
				if s == nil {
					s = emptyTestSession(t)
				}
				resp := s.MakeRequest(t, req, NoExpectedStatus)
				return fmt.Sprint(resp.Code, resp.Body.String())
			}
			get := func(link string) string {
				if text, ok := strings.CutPrefix(link, "markup:"); ok {
					return markup(session, text)
				}
				if link, ok := strings.CutPrefix(link, "preview:"); ok {
					return preview(session, link)
				}
				resp := session.MakeRequest(t, NewRequest(t, "GET", link), NoExpectedStatus)
				if link != "/"+user2.Name || resp.Code != http.StatusOK {
					return fmt.Sprint(resp.Code, resp.Body.String())
				}
				html, err := goquery.OuterHtml(NewHTMLParser(t, resp.Body).Find("#readme_profile"))
				require.NoError(t, err)
				return html
			}
			noCache := func() { require.NoError(t, cache.GetCache().Flush()) }
			// the operations a request made, without those for the settings files of the page's repository
			taken := func() []string {
				got := []string{}
				for _, op := range takeOps() {
					if op != "paths " && op != "paths profile" {
						got = append(got, op)
					}
				}
				return got
			}

			links := map[string]struct {
				shows      string
				cold, warm []string // the operations with an empty cache, and for the next request (a missing file is kept for a minute)
			}{
				"/" + user2.Name: {"The profile of the test", []string{"view profile"}, []string{"blob profile"}},
				webRepo + "/render/branch/main/docs/page.md":                     {"A page of its own", []string{"file "}, []string{}},
				webRepo + "/render/commit/" + head + "/code/sample.tpl":          {"func Sample()", []string{"file "}, []string{}},
				webRepo + "/render/branch/main/code":                             {"404", []string{"file "}, []string{}},
				webRepo + "/render/branch/main/none.md":                          {"404", []string{"file "}, []string{}},
				webRepo + "/render/branch/main/code/--output=x":                  {"a name like an option", []string{"file "}, []string{}},
				webRepo + "/tree-list/branch/main":                               {`"code/sample.tpl"`, []string{"tree "}, []string{"tree "}},
				"preview:" + previewLink(head, "code/sample.tpl", "L3-L4"):       {"Sample", []string{"file "}, []string{}},
				"preview:" + previewLink(head, "code/long.txt", "L1500-L1502"):   {"line 1501 of the sample", []string{"file "}, []string{"file "}}, // too large to keep
				"preview:" + previewLink(head, "code/none.txt", "L1"):            {"", []string{"file "}, []string{}},
				"preview:" + previewLink(head, "code", "L1"):                     {"", []string{"file "}, []string{}},
				"preview:" + previewLink(head, "code/--output=x", "L1"):          {"a name like an option", []string{"file "}, []string{}},
				"preview:" + previewLink(head[:10], "code/sample.tpl", "L3-L4"):  {"Sample", []string{"file "}, []string{"file "}}, // an abbreviated commit ID: not kept
				"preview:" + previewLink(strings.Repeat("0", 40), "a.txt", "L1"): {"", []string{"file "}, []string{}},
			}
			takeOps()
			for link, c := range links {
				noCache()
				restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
				want := get(link)
				restore()
				require.Empty(t, takeOps(), link)
				if c.shows != "" {
					assert.Contains(t, want, c.shows, link)
				}
				assert.NotContains(t, want, "never this one", link)
				assert.NotContains(t, want, "skip.go", link)

				assert.Equal(t, want, get(link), link)
				assert.Equal(t, c.cold, taken(), "empty cache: %s", link)
				assert.Equal(t, want, get(link), "again: %s", link)
				assert.Equal(t, c.warm, taken(), "again: %s", link)

				// no pod that answers, with and without the cache
				restore = test.MockVariableValue(&gitpod.Address, address("http://127.0.0.1:1"))
				assert.Equal(t, want, get(link), "pod down, with the cache: %s", link)
				noCache()
				assert.Equal(t, want, get(link), "pod down: %s", link)
				restore()

				// a pod that dies midway, or answers something else
				for _, after := range []int{0, 3, 90, 700, 5000} {
					dying := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if after == 0 {
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						rec := httptest.NewRecorder()
						handler.ServeHTTP(rec, r)
						body := rec.Body.Bytes()
						w.WriteHeader(rec.Code)
						_, _ = w.Write(body[:min(after, len(body))])
						if after < len(body) {
							panic(http.ErrAbortHandler)
						}
					}))
					restore := test.MockVariableValue(&gitpod.Address, address(dying.URL))
					if link != "/"+user2.Name { // the dying pod serves the page's share only
						noCache()
						assert.Equal(t, want, get(link), "pod dying after %d bytes: %s", after, link)
						assert.Equal(t, want, get(link), "after a pod that died after %d bytes: %s", after, link)
					}
					restore()
					dying.Close()
				}
				takeOps()
			}

			// permissions come first: nothing is read for someone who can't see the code, from the pod or the cache
			anonymous := emptyTestSession(t)
			for link := range links {
				if link, ok := strings.CutPrefix(link, "preview:"); ok {
					assert.Equal(t, "404", preview(nil, link), link)
				} else if link != "/"+user2.Name {
					anonymous.MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)
				}
			}
			assert.Empty(t, takeOps(), "with the cache")
			// a reader without access to the code gets the answer of a file that doesn't exist, whatever the cache has
			other := loginUser(t, "user4")
			noFile := preview(session, previewLink(head, "code/none.txt", "L1"))
			takeOps()
			assert.Equal(t, "404", noFile)
			for _, link := range []string{previewLink(head, "code/sample.tpl", "L3-L4"), previewLink(head, "code/none.txt", "L1"), setting.AppURL + "none/at/all/src/commit/" + head + "/a.txt#L1"} {
				assert.Equal(t, noFile, preview(other, link), link)
				assert.Equal(t, noFile, preview(nil, link), link)
				noCache()
				assert.Equal(t, noFile, preview(other, link), link)
			}
			assert.Empty(t, takeOps(), "with a filled and an empty cache")

			// rendering a text asks nothing, however many links it has: each gets a button, the same for a file that
			// exists, one that doesn't and a repository the reader can't see
			noCache()
			text := "see " + previewLink(head, "code/sample.tpl", "L3-L4") + " and " + previewLink(head, "code/none.txt", "L1") + " and " + previewLink(head, "code/long.txt", "L2") +
				" and " + setting.AppURL + "none/at/all/src/commit/" + head + "/a.txt#L1"
			for _, s := range []*TestSession{session, other} {
				webRepo := webRepo
				if s == other {
					webRepo = "/user2/repo1"
				}
				resp := s.MakeRequest(t, NewRequestWithJSON(t, "POST", webRepo+"/markup", &api.MarkupOption{Text: text, Mode: "comment", Context: webRepo}), http.StatusOK)
				assert.Equal(t, 4, strings.Count(resp.Body.String(), `class="file-preview-toggle`))
				assert.Equal(t, 4, strings.Count(resp.Body.String(), `aria-expanded="false"`))
				assert.NotContains(t, resp.Body.String(), "file-preview-box")
				assert.NotContains(t, resp.Body.String(), "Sample")
			}
			assert.Empty(t, taken(), "rendering a text with links to lines")
			// API output has the links only
			apiResp := MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/markup", &api.MarkupOption{Text: text, Mode: "comment", Context: webRepo}).AddTokenAuth(writeToken), http.StatusOK)
			assert.NotContains(t, apiResp.Body.String(), "<button")
			assert.Contains(t, apiResp.Body.String(), "code/sample.tpl")
			assert.Empty(t, takeOps())

			// a view never wakes a sleeping pod
			kube := &scaleKube{}
			defer test.MockVariableValue(&gitpods.Kube, gitpods.Client(kube))()
			for _, s := range []string{share, profile.StorageShare} {
				_, err = repo_model.SetGitPodState(ctx, s, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
				require.NoError(t, err)
			}
			defer func() {
				for _, s := range []string{share, profile.StorageShare} {
					_, err := repo_model.SetGitPodState(ctx, s, repo_model.GitPodReady, repo_model.GitPodScaledToZero)
					require.NoError(t, err)
				}
			}()
			noCache()
			for link, c := range links {
				if got := get(link); c.shows != "" {
					assert.Contains(t, got, c.shows, "asleep: %s", link)
				}
			}
			assert.Empty(t, kube.scaled(), "not woken")
			assert.Empty(t, takeOps(), "read by the main instance")
		})

		t.Run("commit links and the LFS locks page", func(t *testing.T) {
			defer test.MockVariableValue(&setting.LFS.StartServer, true)()
			token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteIssue)
			write := func(name, content, message string) {
				MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/contents/"+util.PathEscapeSegments(name), &api.CreateFileOptions{
					FileOptions:   api.FileOptions{BranchName: "main", Message: message},
					ContentBase64: base64.StdEncoding.EncodeToString([]byte(content)),
				}).AddTokenAuth(token), http.StatusCreated)
			}
			first, err := gitRepo.GetBranchCommitID("main")
			require.NoError(t, err)
			write("locks/.gitattributes", "*.bin lockable\n", "attributes, after "+first)
			write("locks/a.bin", "a\n", "a file to lock, see "+first[:10]+" and deadbeef00")
			write("locks/b.txt", "b\n", "not lockable")
			second, err := gitRepo.GetBranchCommitID("main")
			require.NoError(t, err)
			missing := strings.Repeat("abcdef0123", 4)

			// an issue with 50 comments: each names commits, some of which the repository has
			var issue api.Issue
			DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/issues", &api.CreateIssueOption{
				Title: "Links to " + first[:12], Body: "See " + first + ", " + second[:8] + " and " + missing + ".",
			}).AddTokenAuth(token), http.StatusCreated), &issue)
			for i := range 50 {
				body := fmt.Sprintf("Comment %d: %s, %s and %s%04x.", i, first[:7+i%20], second, missing[:10], i)
				MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("%s/issues/%d/comments", apiRepo, issue.Index), &api.CreateIssueCommentOption{Body: body}).AddTokenAuth(token), http.StatusCreated)
			}
			for _, path := range []string{"locks/a.bin", "locks/b.txt", "locks/gone.bin", "locks"} {
				session.MakeRequest(t, NewRequestWithValues(t, "POST", webRepo+"/settings/lfs/locks", map[string]string{"path": path}), http.StatusSeeOther)
			}

			commitLink := regexp.MustCompile(`/commit/[0-9a-f]+"`)
			// what a page shows of what this is about: its commit links, or the rows of the locks
			get := func(link string) string {
				var resp *httptest.ResponseRecorder
				if text, ok := strings.CutPrefix(link, "markup:"); ok {
					resp = session.MakeRequest(t, NewRequestWithJSON(t, "POST", webRepo+"/markup", &api.MarkupOption{Text: text, Mode: "comment", Context: webRepo}), http.StatusOK)
				} else {
					resp = session.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK)
				}
				if strings.HasSuffix(link, "/settings/lfs/locks") {
					rows := ""
					NewHTMLParser(t, resp.Body).Find("table tbody tr td:first-child").Each(func(_ int, td *goquery.Selection) {
						rows += fmt.Sprintln(strings.TrimSpace(td.Text()), td.Find("a").Length(), td.Find(".octicon-alert").Length())
					})
					return rows
				}
				return strings.Join(commitLink.FindAllString(resp.Body.String(), -1), " ")
			}
			noCache := func() { require.NoError(t, cache.GetCache().Flush()) }
			taken := func() []string {
				got := []string{}
				for _, op := range takeOps() {
					if op != "paths " {
						got = append(got, op)
					}
				}
				return got
			}

			issueLink := fmt.Sprintf("%s/issues/%d", webRepo, issue.Index)
			many := "" // more words than one operation takes
			for i := range 300 {
				many += fmt.Sprintf("%s%04x ", missing[:8], i)
			}
			pasted := "" // a log, as pasted into a comment
			for i := range 1200 {
				pasted += fmt.Sprintf("%d request 17000%05d took 1234567 ms\n", i, i)
			}
			secondWord := second[:9] // with a letter: a word of digits only waits behind the numbers of the log
			for n := 10; !strings.ContainsAny(secondWord, "abcdef"); n++ {
				secondWord = second[:n]
			}
			links := map[string]struct {
				shows      []string
				cold, warm []string
			}{
				// code is never linked, so nothing in it is asked for
				"markup:```\n" + pasted + "```\n\nbroken since " + first + " and `" + second + "`": {[]string{"/commit/" + first + `"`}, []string{"objects "}, []string{}},
				// more numbers than a question looks up: full IDs and words with a letter come before them
				"markup:" + pasted + "\nbroken since " + first + " or " + secondWord: {[]string{"/commit/" + first + `"`, "/commit/" + secondWord + `"`}, []string{"objects "}, []string{"objects "}}, // the next request asks for more of the numbers
				issueLink:                        {[]string{"/commit/" + first + `"`, "/commit/" + second[:8] + `"`, "/commit/" + first[:7] + `"`}, []string{"objects "}, []string{}},
				webRepo + "/commits/branch/main": {[]string{"/commit/" + first + `"`, "/commit/" + first[:10] + `"`}, []string{"commits "}, []string{"commits "}}, // listed with what its messages name
				"markup:" + first[:9] + " or " + missing + " twice " + first[:9]: {[]string{"/commit/" + first[:9] + `"`}, []string{"objects "}, []string{}},
				"markup:" + many + first:        {[]string{"/commit/" + first + `"`}, []string{"objects ", "objects "}, []string{}},
				"markup:no commit here":         {nil, []string{}, []string{}},
				webRepo + "/settings/lfs/locks": {[]string{"locks/a.bin 1 0", "locks/b.txt 1 1", "locks/gone.bin 0 0", "locks 0 1"}, []string{"lockables "}, []string{"lockables "}},
			}
			takeOps()
			for link, c := range links {
				noCache()
				restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
				want := get(link)
				restore()
				require.Empty(t, takeOps(), link)
				for _, shows := range c.shows {
					assert.Contains(t, want, shows, link)
				}
				assert.NotContains(t, want, missing[:8], link)
				assert.NotContains(t, want, "deadbeef00", link)

				noCache()
				assert.Equal(t, want, get(link), link)
				assert.Equal(t, c.cold, taken(), "empty cache: %s", link)
				assert.Equal(t, want, get(link), "again: %s", link)
				assert.Equal(t, c.warm, taken(), "again: %s", link)

				// no pod that answers, with and without the cache
				restore = test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })
				assert.Equal(t, want, get(link), "pod down, with the cache: %s", link)
				noCache()
				assert.Equal(t, want, get(link), "pod down: %s", link)
				restore()

				// a pod that dies midway, or answers something else
				for _, after := range []int{0, 1, 3} {
					dying := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if after == 0 {
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						handler.ServeHTTP(&dyingWriter{ResponseWriter: w, left: after}, r)
					}))
					restore := test.MockVariableValue(&gitpod.Address, func(string) string { return dying.URL })
					noCache()
					assert.Equal(t, want, get(link), "pod dying after %d bytes: %s", after, link)
					assert.Equal(t, want, get(link), "after a pod that died after %d bytes: %s", after, link)
					restore()
					dying.Close()
				}
				takeOps()
			}

			// pages with several texts ask once for all of them
			for i := range 4 {
				body := fmt.Sprintf("Text %d names %s%04x and %s.", i, missing[:10], i, first[:8+i])
				MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/releases", &api.CreateReleaseOption{TagName: fmt.Sprintf("links-%d", i), Target: "main", Title: "r", Note: body}).AddTokenAuth(token), http.StatusCreated)
				MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/milestones", &api.CreateMilestoneOption{Title: fmt.Sprintf("links %d", i), Description: body}).AddTokenAuth(token), http.StatusCreated)
			}
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/contents/review.txt", &api.CreateFileOptions{
				FileOptions:   api.FileOptions{BranchName: "main", NewBranchName: "links-review", Message: "for review, after " + first[:11]},
				ContentBase64: base64.StdEncoding.EncodeToString([]byte("one\ntwo\nthree\nfour\n")),
			}).AddTokenAuth(token), http.StatusCreated)
			var pull api.PullRequest
			DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/pulls", &api.CreatePullRequestOption{Head: "links-review", Base: "main", Title: "Review of links"}).AddTokenAuth(token), http.StatusCreated), &pull)
			var review []api.CreatePullReviewComment
			for i := range 4 {
				review = append(review, api.CreatePullReviewComment{Path: "review.txt", NewLineNum: int64(i + 1), Body: fmt.Sprintf("Line %d: as in %s, not %s%04x", i, first[:8+i], missing[:10], i)})
			}
			MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("%s/pulls/%d/reviews", apiRepo, pull.Index), &api.CreatePullReviewOptions{Event: "COMMENT", Body: "see " + second[:9], Comments: review}).AddTokenAuth(token), http.StatusOK)
			for _, link := range []string{
				webRepo + "/releases", webRepo + "/milestones", webRepo + "/branches", webRepo + "/graph", "/?repo=none",
				fmt.Sprintf("%s/pulls/%d", webRepo, pull.Index), fmt.Sprintf("%s/pulls/%d/files", webRepo, pull.Index), fmt.Sprintf("%s/pulls/%d/commits", webRepo, pull.Index),
			} {
				noCache()
				takeOps()
				got := get(link)
				ops := taken()
				assert.LessOrEqual(t, len(slices.DeleteFunc(slices.Clone(ops), func(op string) bool { return op != "objects " })), 1, "%s: %v", link, ops)
				if !strings.HasSuffix(link, "/branches") && !strings.HasPrefix(link, "/?") {
					assert.Contains(t, got, "/commit/"+first[:8], link)
				}
				assert.NotContains(t, got, missing[:8], link)
			}

			// a pull request with a push after it was opened and no commit ID in its texts asks nothing: the push
			// comment's content is data with the pushed commits' IDs, not a text
			for _, message := range []string{"a plain change", "one more plain change"} {
				opts := &api.CreateFileOptions{
					FileOptions:   api.FileOptions{BranchName: "main", NewBranchName: "links-plain", Message: message},
					ContentBase64: base64.StdEncoding.EncodeToString([]byte(message)),
				}
				if message != "a plain change" {
					opts.BranchName, opts.NewBranchName = "links-plain", ""
				}
				MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/contents/"+url.PathEscape(message+".txt"), opts).AddTokenAuth(token), http.StatusCreated)
				if message == "a plain change" {
					DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/pulls", &api.CreatePullRequestOption{Head: "links-plain", Base: "main", Title: "Plain"}).AddTokenAuth(token), http.StatusCreated), &pull)
				}
			}
			plain := fmt.Sprintf("%s/pulls/%d", webRepo, pull.Index)
			require.Eventually(t, func() bool { // the push comment is written after the push
				return strings.Contains(session.MakeRequest(t, NewRequest(t, "GET", plain), http.StatusOK).Body.String(), "one more plain change")
			}, 10*time.Second, 100*time.Millisecond)
			noCache()
			takeOps()
			assert.Empty(t, get(plain))
			assert.NotContains(t, taken(), "objects ")

			// permissions come first: nothing is asked for someone who can't see the page, with or without the cache
			anonymous := emptyTestSession(t)
			for _, fill := range []bool{true, false} {
				noCache()
				if fill {
					get(issueLink)
					takeOps()
				}
				for link := range links {
					if text, ok := strings.CutPrefix(link, "markup:"); ok {
						MakeRequest(t, NewRequestWithJSON(t, "POST", webRepo+"/markup", &api.MarkupOption{Text: text, Mode: "comment", Context: webRepo}), http.StatusNotFound)
					} else {
						anonymous.MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)
					}
				}
				// a text of another repository that names this one's commits asks about its own repository only
				resp := loginUser(t, "user4").MakeRequest(t, NewRequestWithJSON(t, "POST", "/user2/repo1/markup", &api.MarkupOption{Text: first + " " + second[:10], Mode: "comment", Context: "/user2/repo1"}), http.StatusOK)
				assert.NotContains(t, resp.Body.String(), "/commit/")
				assert.Empty(t, takeOps(), "cache filled: %v", fill)
			}

			// a view never wakes a sleeping pod
			kube := &scaleKube{}
			defer test.MockVariableValue(&gitpods.Kube, gitpods.Client(kube))()
			_, err = repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
			require.NoError(t, err)
			defer func() {
				_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodReady, repo_model.GitPodScaledToZero)
				require.NoError(t, err)
			}()
			noCache()
			for link, c := range links {
				got := get(link)
				for _, shows := range c.shows {
					assert.Contains(t, got, shows, "asleep: %s", link)
				}
			}
			assert.Empty(t, kube.scaled(), "not woken")
			assert.Empty(t, takeOps(), "read by the main instance")
		})

		t.Run("settings files", func(t *testing.T) {
			writeToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
			issueToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeReadRepository, auth_model.AccessTokenScopeReadIssue)
			write := func(apiRepo, branch, name, content string) {
				MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/contents/"+util.PathEscapeSegments(name), &api.CreateFileOptions{
					FileOptions:   api.FileOptions{BranchName: "main", NewBranchName: branch, Message: name},
					ContentBase64: base64.StdEncoding.EncodeToString([]byte(content)),
				}).AddTokenAuth(writeToken), http.StatusCreated)
			}
			before, err := gitRepo.GetBranchCommitID("main")
			require.NoError(t, err)
			form := "name: Bug\nabout: A bug\ntitle: \"[bug] \"\nref: main\nbody:\n  - type: textarea\n    id: what\n    attributes:\n      label: What happened\n"
			for name, content := range map[string]string{
				".github/Funding.YML":                   "custom: test.local\n", // found in any case of its name
				".editorconfig":                         "root = true\n[*.go]\nindent_style = tab\ntab_width = 3\n",
				"tabs.go":                               "package tabs\n",
				".forgejo/ISSUE_TEMPLATE/bug.yaml":      form,
				".forgejo/ISSUE_TEMPLATE/broken.yaml":   "name: Broken\nabout: no body\n",
				".forgejo/ISSUE_TEMPLATE/note.md":       "---\nname: Note\nabout: A note\ntitle: Note\n---\n\nWrite the note here.\n",
				".forgejo/ISSUE_TEMPLATE/sub/deep.md":   "---\nname: Deep\nabout: never one\n---\n\nIn a folder of the folder.\n",
				".forgejo/ISSUE_TEMPLATE/config.yaml":   "blank_issues_enabled: true\ncontact_links:\n  - name: Chat\n    url: https://chat.example.com\n    about: Ask there\n",
				".github/ISSUE_TEMPLATE/ignored.md":     "---\nname: Ignored\nabout: of a later folder\n---\n\nOf another folder.\n",
				".forgejo/PULL_REQUEST_TEMPLATE.md":     "What this pull request changes, from the template.\n",
				"docs/other.md":                         "Another file, named by the link.\n",
				".forgejo/ISSUE_TEMPLATE/--output=x.md": "---\nname: Option\nabout: no option of git\n---\n\nA name like an option.\n",
			} {
				write(apiRepo, "", name, content)
			}
			write(apiRepo, "settings-feature", "feature.txt", "feature\n")

			// a repository without templates takes those of its organization's ".forgejo" repository, which is on no
			// routed share
			_, err = repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{Name: "plain", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID, IsPrivate: true})
			require.NoError(t, err)
			_, err = repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{Name: ".forgejo", Readme: "Default", AutoInit: true, DefaultBranch: "main", IsPrivate: true})
			require.NoError(t, err)
			write("/api/v1/repos/"+org3.Name+"/.forgejo", "", ".forgejo/ISSUE_TEMPLATE/org.md", "---\nname: Of the organization\nabout: From the fallback\n---\n\nThe template of the organization.\n")
			plain := "/" + org3.Name + "/opspod/plain"

			// what a page shows of the settings files, or the whole answer of the API
			get := func(link string) string {
				if strings.HasPrefix(link, "/api/") {
					resp := MakeRequest(t, NewRequest(t, "GET", link).AddTokenAuth(issueToken), NoExpectedStatus)
					return fmt.Sprint(resp.Code, resp.Body.String())
				}
				resp := session.MakeRequest(t, NewRequest(t, "GET", link), NoExpectedStatus)
				if resp.Code != http.StatusOK {
					return fmt.Sprint(resp.Code, resp.Header().Get("Location"))
				}
				doc := NewHTMLParser(t, resp.Body)
				var page strings.Builder
				for _, part := range []string{"#funding-modal", ".donation.button", ".non-diff-file-content", ".page-content .ui.container"} {
					doc.Find(part).Each(func(_ int, s *goquery.Selection) {
						html, err := goquery.OuterHtml(s)
						require.NoError(t, err)
						if class, _ := s.Attr("class"); part == ".non-diff-file-content" {
							html = class // the tab size, from .editorconfig
						}
						page.WriteString(html)
					})
				}
				require.NotZero(t, page.Len(), link)
				return page.String()
			}
			noCache := func() { require.NoError(t, cache.GetCache().Flush()) }
			podAt := func(h http.HandlerFunc) func() {
				pod := httptest.NewServer(h)
				restore := test.MockVariableValue(&gitpod.Address, func(string) string { return pod.URL })
				return func() { restore(); pod.Close() }
			}
			paths := func() (n int) {
				for _, op := range takeOps() {
					if op == "paths " {
						n++
					}
				}
				return n
			}

			template := url.QueryEscape(".forgejo/ISSUE_TEMPLATE/")
			links := map[string]struct {
				shows string // what the page must show
				paths int    // the calls for paths that a page of an empty cache makes
			}{
				webRepo:                              {"https://test.local", 1},
				webRepo + "/src/branch/main/tabs.go": {"tab-size-3", 1},
				webRepo + "/issues":                  {"", 2},
				webRepo + "/issues/new/choose":       {"Ask there", 2},
				webRepo + "/issues/new":              {"", 2},
				webRepo + "/issues/new?template=" + template + "bug.yaml":              {"What happened", 2},
				webRepo + "/issues/new?template=" + template + "note.md":               {"Write the note here.", 2},
				webRepo + "/issues/new?template=" + template + "broken.yaml":           {"", 2},
				webRepo + "/issues/new?template=" + template + "sub%2Fdeep.md":         {"", 2},
				webRepo + "/issues/new?template=" + template + "--output%3Dx.md":       {"A name like an option.", 2},
				webRepo + "/issues/new?template=docs%2Fother.md":                       {"", 2}, // no template: only a folder's files are
				webRepo + "/issues/new?template=.github%2FISSUE_TEMPLATE%2Fignored.md": {"Of another folder.", 2},
				webRepo + "/compare/main...settings-feature":                           {"from the template.", 2},
				webRepo + "/compare/main...settings-feature?template=docs%2Fother.md":  {"named by the link.", 3},
				webRepo + "/compare/main...settings-feature?template=docs%2Fnone.md":   {"", 3},
				webRepo + "/compare/main...settings-feature?template=..%2Fother.md":    {"", 2}, // no path of a repository: read here
				plain + "/issues/new/choose":                                           {"From the fallback", 2},
				plain + "/issues/new?template=" + template + "org.md":                  {"The template of the organization.", 2},
				plain + "/compare/main...main":                                         {"", 2},
				apiRepo + "/issue_templates":                                           {`"name":"Bug"`, 1},
				apiRepo + "/issue_config":                                              {"chat.example.com", 1},
				apiRepo + "/issue_config/validate":                                     {`"valid":true`, 1},
				apiRepo + "/editorconfig/tabs.go":                                      {`"indent_style":"tab"`, 1},
				apiRepo + "/editorconfig/tabs.go?ref=" + before:                        {"404", 1},
				apiRepo + "/editorconfig/tabs.go?ref=settings-feature":                 {`"indent_style":"tab"`, 1},
			}
			takeOps()
			for link, c := range links {
				noCache()
				restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
				want := get(link)
				restore()
				require.Empty(t, takeOps())
				if c.shows != "" {
					assert.Contains(t, want, c.shows, link)
				}
				assert.NotContains(t, want, "In a folder of the folder.", link)

				assert.Equal(t, want, get(link), link)
				assert.Equal(t, c.paths, paths(), "calls for paths, empty cache: %s", link)
				assert.Equal(t, want, get(link), "from the cache: %s", link)
				assert.Zero(t, paths(), "calls for paths, from the cache: %s", link)

				// no pod that answers, with and without the cache
				restore = test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })
				assert.Equal(t, want, get(link), "pod down: %s", link)
				noCache()
				assert.Equal(t, want, get(link), "pod down, no cache: %s", link)
				restore()

				// a pod that dies after the first path, in the middle of a file and near the end, one of a version that
				// doesn't know the operation, and one that sends something else
				for _, after := range []int{3, 90, 400, 2000} {
					noCache()
					restore = podAt(func(w http.ResponseWriter, r *http.Request) {
						handler.ServeHTTP(&dyingWriter{ResponseWriter: w, left: after}, r)
					})
					assert.Equal(t, want, get(link), "pod dies after %d bytes: %s", after, link)
					restore()
				}
				for name, answer := range map[string]http.HandlerFunc{
					"an older version": func(w http.ResponseWriter, r *http.Request) {
						http.Error(w, "unknown operation", http.StatusBadRequest)
					},
					"no paths": func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, strings.Repeat("no paths at all ", 100)) },
					"nothing":  func(w http.ResponseWriter, r *http.Request) {},
				} {
					noCache()
					restore = podAt(answer)
					assert.Equal(t, want, get(link), "pod answers %s: %s", name, link)
					restore()
					assert.Equal(t, want, get(link), "and its answer isn't kept: %s", link)
				}
				takeOps()
			}

			// a push to the default branch keeps the files, so the pages after it make no call for them
			noCache()
			write(apiRepo, "", "pushed-settings.txt", "pushed\n")
			takeOps()
			for _, link := range []string{webRepo, webRepo + "/issues/new/choose", webRepo + "/compare/main...settings-feature", apiRepo + "/issue_templates", apiRepo + "/editorconfig/tabs.go"} {
				get(link)
				assert.Zero(t, paths(), "after a push: %s", link)
			}

			// a push changes what the pages show at once
			write(apiRepo, "", ".forgejo/ISSUE_TEMPLATE/later.md", "---\nname: Later\nabout: Added later\n---\n\nAdded by a later push.\n")
			assert.Contains(t, get(webRepo+"/issues/new/choose"), "Added later")
			MakeRequest(t, NewRequestWithJSON(t, "DELETE", apiRepo+"/contents/.github/Funding.YML", &api.DeleteFileOptions{
				FileOptions: api.FileOptions{BranchName: "main", Message: "no funding"}, SHA: func() string {
					var c api.ContentsResponse
					DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", apiRepo+"/contents/.github/Funding.YML").AddTokenAuth(token), http.StatusOK), &c)
					return c.SHA
				}(),
			}).AddTokenAuth(writeToken), http.StatusOK)
			resp := session.MakeRequest(t, NewRequest(t, "GET", webRepo), http.StatusOK)
			assert.NotContains(t, resp.Body.String(), "funding-modal")

			// paths that are no files where a settings file is looked for: a folder, a submodule, a symbolic link. No
			// page fails on them, and the pod answers as the main instance does.
			for name, mode := range map[string]string{"odd-folders": "folder", "odd-modules": "160000", "odd-links": "120000"} {
				odd, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{Name: name, Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID, IsPrivate: true})
				require.NoError(t, err)
				index := filepath.Join(t.TempDir(), "index")
				plumb := func(stdin string, args ...string) string {
					cmd := exec.Command("git", args...)
					cmd.Dir = odd.RepoPath()
					cmd.Stdin = strings.NewReader(stdin)
					cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index, "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com",
						"GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
					out, err := cmd.Output()
					require.NoError(t, err, args)
					return strings.TrimSpace(string(out))
				}
				parent := plumb("", "rev-parse", "refs/heads/main")
				plumb("", "read-tree", parent)
				plumb("", "update-index", "--add", "--cacheinfo", "100644,"+plumb("package tabs\n", "hash-object", "-w", "--stdin")+",tabs.go")
				for _, settingsFile := range []string{
					"FUNDING.yml", ".editorconfig", ".forgejo/ISSUE_TEMPLATE/config.yaml", ".forgejo/ISSUE_TEMPLATE/odd.md",
					".forgejo/ISSUE_TEMPLATE/odd.yaml", "ISSUE_TEMPLATE.md", "PULL_REQUEST_TEMPLATE.md",
				} {
					switch mode {
					case "folder":
						plumb("", "update-index", "--add", "--cacheinfo", "100644,"+plumb("in a folder\n", "hash-object", "-w", "--stdin")+","+settingsFile+"/x.txt")
					case "160000":
						plumb("", "update-index", "--add", "--cacheinfo", mode+","+parent+","+settingsFile)
					default:
						plumb("", "update-index", "--add", "--cacheinfo", mode+","+plumb("tabs.go", "hash-object", "-w", "--stdin")+","+settingsFile)
					}
				}
				plumb("", "update-ref", "refs/heads/main", plumb("odd\n", "commit-tree", plumb("", "write-tree"), "-p", parent))
				_, err = repo_module.SyncRepoBranches(ctx, odd.ID, user2.ID)
				require.NoError(t, err)

				oddWeb, oddAPI := "/"+org3.Name+"/opspod/"+name, "/api/v1/repos/"+org3.Name+"/opspod/"+name+"/-"
				takeOps()
				for _, link := range []string{
					oddWeb, oddWeb + "/src/branch/main/tabs.go", oddWeb + "/issues", oddWeb + "/issues/new/choose", oddWeb + "/issues/new",
					oddWeb + "/issues/new?template=" + template + "odd.md", oddWeb + "/issues/new?template=" + template + "odd.yaml",
					oddWeb + "/compare/main...main", oddWeb + "/compare/main...main?template=FUNDING.yml",
					oddAPI + "/issue_templates", oddAPI + "/issue_config", oddAPI + "/issue_config/validate", oddAPI + "/editorconfig/tabs.go",
				} {
					noCache()
					restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
					want := get(link)
					restore()
					require.Empty(t, takeOps())
					// a link's content is its target, which is no .editorconfig: the API answers 500 for one that can't
					// be parsed, as it did before
					if mode != "120000" || !strings.HasSuffix(link, "/editorconfig/tabs.go") {
						assert.False(t, strings.HasPrefix(want, "500"), "%s: %s", link, want)
					}
					assert.NotContains(t, want, "Internal Server Error", link)
					assert.Equal(t, want, get(link), link)
					assert.Positive(t, paths(), "read by the pod: %s", link)
					assert.Equal(t, want, get(link), "from the cache: %s", link)
					restore = test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })
					noCache()
					assert.Equal(t, want, get(link), "pod down: %s", link)
					restore()
					takeOps()
				}
			}

			// permissions come first: nothing is read for someone who can't see the repository, from the pod or the cache
			get(webRepo + "/issues/new/choose")
			takeOps()
			for _, link := range []string{webRepo, webRepo + "/issues/new/choose", webRepo + "/compare/main...settings-feature"} {
				resp := MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)
				assert.NotContains(t, resp.Body.String(), "Ask there", link)
			}
			for _, link := range []string{"/issue_templates", "/issue_config", "/editorconfig/tabs.go"} {
				MakeRequest(t, NewRequest(t, "GET", apiRepo+link), http.StatusNotFound)
			}
			noCache()
			for _, link := range []string{webRepo, webRepo + "/issues/new/choose", apiRepo + "/issue_templates"} {
				MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)
			}
			assert.Empty(t, takeOps())

			// and a sleeping pod isn't woken for them
			kube := &scaleKube{}
			defer test.MockVariableValue(&gitpods.Kube, gitpods.Client(kube))()
			_, err = repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
			require.NoError(t, err)
			defer func() {
				_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodReady, repo_model.GitPodScaledToZero)
				require.NoError(t, err)
			}()
			noCache()
			assert.Contains(t, get(webRepo+"/issues/new/choose"), "Added later")
			assert.Empty(t, kube.scaled(), "not woken")
			assert.Empty(t, takeOps(), "read in the main instance")
		})

		t.Run("file pages without the repository on the main instance", func(t *testing.T) {
			writeToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/tags", &api.CreateTagOption{TagName: "v1/final", Target: "main"}).AddTokenAuth(writeToken), http.StatusCreated)
			head, err := gitRepo.GetBranchCommitID("main")
			require.NoError(t, err)
			var readme api.ContentsResponse
			DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", apiRepo+"/contents/README.md").AddTokenAuth(token), http.StatusOK), &readme)

			pages := []string{
				webRepo, webRepo + "/src/branch/main", webRepo + "/src/branch/main/dir", webRepo + "/src/branch/main/README.md",
				webRepo + "/src/tag/v1/final/README.md", webRepo + "/src/commit/" + head + "/README.md",
				webRepo + "/raw/branch/main/README.md", webRepo + "/raw/tag/v1/final/README.md", webRepo + "/raw/commit/" + head + "/README.md",
				webRepo + "/media/branch/main/README.md", webRepo + "/raw/blob/" + readme.SHA, webRepo + "/media/blob/" + readme.SHA,
				webRepo + "/render/branch/main/README.md", webRepo + "/tree-list/branch/main", webRepo + "/lastcommit/" + head + "/dir",
			}
			// what a page shows apart from what differs between two requests for it
			perRequest := regexp.MustCompile(`(?s)<footer.*|csrf[^\n]*|data-(?:url|id|seconds)="[^"]*"`)
			view := func(link string) string {
				resp := session.MakeRequest(t, NewRequest(t, "GET", link), http.StatusOK)
				return perRequest.ReplaceAllString(resp.Body.String(), "")
			}
			with := map[string]string{}
			for _, link := range pages {
				with[link] = view(link) // this also keeps the number of commits, which the main instance counts (#812)
			}

			// the refs the database doesn't have are found in the repository
			short := view(webRepo + "/src/commit/" + head[:10] + "/README.md")
			assert.Contains(t, short, "README.md")
			session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/src/branch/none/README.md"), http.StatusNotFound)
			session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/src/tag/none/README.md"), http.StatusNotFound)
			session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/raw/blob/"+strings.Repeat("0", 40)), http.StatusNotFound)
			// a full commit ID is taken as it is: the pod says that no commit has it
			for _, link := range []string{"/src/commit/", "/raw/commit/", "/tree-list/commit/"} {
				session.MakeRequest(t, NewRequest(t, "GET", webRepo+link+strings.Repeat("1", 40)+"/README.md"), http.StatusNotFound)
			}
			// an empty repository has nothing for the pod to read: its page is made as before
			_, err = repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{Name: "void", GroupID: group.ID, IsPrivate: true})
			require.NoError(t, err)
			takeOps()
			assert.Contains(t, view("/"+org3.Name+"/opspod/void"), "empty-repo-guide")
			assert.Empty(t, takeOps())
			// a feed reads the history, in the repository
			for _, link := range []string{webRepo + "/src/branch/main", webRepo + "/src/branch/main/README.md"} {
				feed := session.MakeRequest(t, NewRequest(t, "GET", link).SetHeader("Accept", "application/rss+xml"), http.StatusOK)
				assert.Contains(t, feed.Body.String(), "<rss", link)
			}

			// no pod that answers, a pod that dies midway, a pod that sleeps and pods off: the same pages
			kube := &scaleKube{}
			restoreKube := test.MockVariableValue(&gitpods.Kube, gitpods.Client(kube))
			for name, set := range map[string]func() func(){
				"pod down": func() func() {
					return test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })
				},
				"pod dies": func() func() {
					dying := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						handler.ServeHTTP(&dyingWriter{ResponseWriter: w, left: 30}, r)
					}))
					restore := test.MockVariableValue(&gitpod.Address, func(string) string { return dying.URL })
					return func() { restore(); dying.Close() }
				},
				"pod sleeps": func() func() {
					_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
					require.NoError(t, err)
					return func() {
						_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodReady, repo_model.GitPodScaledToZero)
						require.NoError(t, err)
					}
				},
				"pods off": func() func() { return test.MockVariableValue(&setting.GitPods.Enabled, false) },
			} {
				restore := set()
				require.NoError(t, cache.GetCache().Flush())
				takeOps()
				for _, link := range pages {
					assert.Equal(t, with[link], view(link), "%s: %s", name, link)
				}
				if name == "pod sleeps" || name == "pods off" {
					assert.Empty(t, takeOps(), name)
				}
				restore()
			}
			assert.Empty(t, kube.scaled(), "not woken")
			restoreKube()
			takeOps()

			commits, err := git.CommitsCount(ctx, git.CommitsCountOptions{RepoPath: repo.RepoPath(), Revision: []string{head}})
			require.NoError(t, err)
			assert.Contains(t, with[webRepo], fmt.Sprintf("<b>%d</b>", commits))
			// the pod has the repository only while it answers, the main instance never
			away := repo.RepoPath() + ".pod"
			require.NoError(t, os.Rename(repo.RepoPath(), away))
			inPod = func(serve func()) {
				require.NoError(t, os.Rename(away, repo.RepoPath()))
				defer func() { require.NoError(t, os.Rename(repo.RepoPath(), away)) }()
				serve()
			}
			defer func() {
				inPod = func(serve func()) { serve() }
				require.NoError(t, os.Rename(away, repo.RepoPath()))
			}()
			for _, fill := range []bool{true, false} {
				if !fill {
					require.NoError(t, cache.GetCache().Flush())
				}
				for _, link := range pages {
					takeOps()
					assert.Equal(t, with[link], view(link), "%s (filled cache: %v)", link, fill)
					assert.LessOrEqual(t, len(takeOps()), 2, link) // the page, and the settings files once they are no longer kept
				}
			}

			session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/src/commit/"+strings.Repeat("1", 40)+"/README.md"), http.StatusNotFound)
			// The number of commits on the home page: the pod counts it with the view when the main instance doesn't have
			// it, which then keeps it; from a push on it has it, and nobody counts.
			takeCounts := func() int {
				mu.Lock()
				defer mu.Unlock()
				n := counts
				counts = 0
				return n
			}
			restoreTTL := test.MockVariableValue(&setting.CacheService.TTL, time.Hour)
			require.NoError(t, cache.GetCache().Flush())
			takeCounts()
			assert.Equal(t, with[webRepo], view(webRepo))
			assert.Equal(t, with[webRepo], view(webRepo))
			assert.Equal(t, 1, takeCounts())
			require.NoError(t, cache.GetCache().Flush())
			kept, err := cache.GetInt64(repo.GetCommitsCountCacheKey("main", true), func() (int64, error) { return commits, nil })
			require.NoError(t, err)
			assert.Equal(t, commits, kept)
			assert.Equal(t, with[webRepo], view(webRepo))
			assert.Zero(t, takeCounts())
			restoreTTL()

			// what the database doesn't know is found in the repository: without it, there is no such page
			session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/src/branch/none/README.md"), http.StatusInternalServerError)
			takeOps()
		})

		t.Run("blame", func(t *testing.T) {
			// a history with what a blame has to show as before: a rename, .git-blame-ignore-revs that works and one
			// that doesn't, CRLF, a very long line, binary and empty files, an LFS pointer, a symbolic link, a
			// submodule, a folder and an author whose name isn't UTF-8
			index := filepath.Join(t.TempDir(), "index")
			plumb := func(stdin, author string, args ...string) string {
				cmd := exec.Command("git", args...)
				cmd.Dir = gitRepo.Path
				cmd.Stdin = strings.NewReader(stdin)
				cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index, "GIT_AUTHOR_NAME="+author, "GIT_AUTHOR_EMAIL=blame@example.com",
					"GIT_COMMITTER_NAME=c", "GIT_COMMITTER_EMAIL=c@example.com")
				out, err := cmd.Output()
				require.NoError(t, err, args)
				return strings.TrimSpace(string(out))
			}
			commit := func(author, message, parent string, files ...string) string {
				for i := 0; i < len(files); i += 3 {
					if files[i] == "-" {
						plumb("0 "+strings.Repeat("0", 40)+"\t"+files[i+1]+"\n", author, "update-index", "--index-info")
						continue
					}
					id := files[i+2]
					if files[i] != "160000" {
						id = plumb(files[i+2], author, "hash-object", "-w", "--stdin")
					}
					plumb("", author, "update-index", "--add", "--cacheinfo", files[i]+","+id+","+files[i+1])
				}
				args := []string{"commit-tree", plumb("", author, "write-tree")}
				if parent != "" {
					args = append(args, "-p", parent)
				}
				return plumb(message, author, args...)
			}
			plumb("", "a", "read-tree", "--empty")
			c1 := commit("Andr\xe9", "first\n\nwith a body\n", "",
				"100644", "old.txt", "one\ntwo\nthree\n",
				"100644", "crlf.txt", "a\r\nb\r\n",
				"100644", "long.txt", strings.Repeat("x", 10000)+"\nshort\n",
				"100644", "image.png", "\x89PNG\r\n\x1a\n"+strings.Repeat("\x00", 200),
				"100644", "empty", "",
				"100644", "lfs.txt", "version https://git-lfs.github.com/spec/v1\noid sha256:"+strings.Repeat("a", 64)+"\nsize 12\n",
				"100644", "dir/inner.txt", "inner\n",
				"100644", ".gitattributes", "crlf.txt linguist-language=Go\n",
				"120000", "link", "old.txt",
				"160000", "sub", sha)
			c2 := commit("b", "second", c1, "-", "old.txt", "", "100644", "new.txt", "one\nTWO\nthree\n", "100644", "crlf.txt", "a\r\nB\r\n")
			c3 := commit("b", "ignore", c2, "100644", ".git-blame-ignore-revs", c2+"\n")
			c4 := commit("b", "faulty", c3, "100644", ".git-blame-ignore-revs", "not a rev\n")
			tag := plumb("object "+c2+"\ntype commit\ntag blamed\ntagger t <t@example.com> 1700000000 +0000\n\nblamed\n", "a", "mktag")
			tree := plumb("", "a", "rev-parse", c2+"^{tree}")
			blob := plumb("", "a", "rev-parse", c2+":new.txt")

			repo256, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
				Name: "api256", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID, IsPrivate: true, ObjectFormatName: "sha256",
			})
			require.NoError(t, err)
			require.Equal(t, share, repo256.StorageShare)

			web := func(c, p string) string { return webRepo + "/blame/commit/" + c + "/" + p }
			apiBlame := func(p, query string) string { return "api:" + apiRepo + "/blame/" + p + "?" + query }
			links := []string{
				web(c2, "new.txt"), web(c3, "new.txt"), web(c3, "new.txt?bypass-blame-ignore=true"), web(c4, "new.txt"), web(c1, "old.txt"),
				web(c2, "crlf.txt"), web(c1, "long.txt"), web(c1, "image.png"), web(c1, "empty"), web(c1, "lfs.txt"), web(c1, "link"),
				web(c1, "sub"), web(c1, "dir"), web(c1, "none"), web(tag, "new.txt"), web(c2[:10], "new.txt"),
				webRepo + "256/blame/branch/main/README.md",
				apiBlame("new.txt", "ref="+c2), apiBlame("new.txt", "ref="+c4), apiBlame("crlf.txt", "ref="+c2),
				apiBlame("long.txt", "ref="+c1), apiBlame("image.png", "ref="+c1), apiBlame("empty", "ref="+c1), apiBlame("lfs.txt", "ref="+c1),
				apiBlame("link", "ref="+c1), apiBlame("sub", "ref="+c1), apiBlame("dir", "ref="+c1), apiBlame("none", "ref="+c1),
				apiBlame("new.txt", "ref="+tag), apiBlame("new.txt", "ref="+c2+"&from=2&to=2"), apiBlame("new.txt", "ref="+c2+"&from=3&to=9"),
				apiBlame("new.txt", "ref="+c2+"&from=4"), apiBlame("new.txt", "ref="+c2+"&from=x"), apiBlame("none", "ref="+c2+"&from=x"),
				"api:/api/v1/repos/" + org3.Name + "/opspod/api256/-/blame/README.md?",
			}
			// a tree, a blob and an annotated tag where a commit is expected are looked up on the main instance, which
			// asks nothing of a pod when it finds no commit
			noCall := []string{web(tree, "new.txt"), web(blob, "new.txt"), apiBlame("new.txt", "ref="+tree), apiBlame("new.txt", "ref="+blob)}
			links = append(links, noCall...)

			// what the page and the API answer, apart from what differs between two requests
			get := func(link string) string {
				if apiLink, ok := strings.CutPrefix(link, "api:"); ok {
					resp := MakeRequest(t, NewRequest(t, "GET", apiLink).AddTokenAuth(token), NoExpectedStatus)
					return fmt.Sprint(resp.Code, " ", resp.Body.String())
				}
				resp := session.MakeRequest(t, NewRequest(t, "GET", link), NoExpectedStatus)
				if resp.Code != http.StatusOK {
					return fmt.Sprint(resp.Code)
				}
				var page strings.Builder
				NewHTMLParser(t, resp.Body).Find(".page-content .ui.message, .non-diff-file-content").Each(func(_ int, s *goquery.Selection) {
					html, err := goquery.OuterHtml(s)
					require.NoError(t, err)
					page.WriteString(html)
				})
				require.NotZero(t, page.Len(), link)
				return page.String()
			}
			blames := func() []string {
				var got []string
				for _, op := range takeOps() {
					if op != "paths " { // the settings files of the page, with an empty cache
						got = append(got, op)
					}
				}
				return got
			}
			dying := func(after int) func() {
				pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					handler.ServeHTTP(&dyingWriter{ResponseWriter: w, left: after}, r)
				}))
				restore := test.MockVariableValue(&gitpod.Address, func(string) string { return pod.URL })
				return func() { restore(); pod.Close() }
			}
			takeOps()
			for _, link := range links {
				restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
				want := get(link)
				restore()
				require.Empty(t, takeOps(), link)

				assert.Equal(t, want, get(link), "with a pod: %s", link)
				if slices.Contains(noCall, link) {
					assert.Empty(t, blames(), link)
				} else {
					assert.Equal(t, []string{"blame "}, blames(), "one call to the pod: %s", link)
				}

				restore = test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })
				assert.Equal(t, want, get(link), "pod down: %s", link)
				restore()
				for _, after := range []int{20, 600, 5000} {
					restore = dying(after)
					assert.Equal(t, want, get(link), "pod dies after %d bytes: %s", after, link)
					restore()
				}
				takeOps()
			}

			// what the page must show, from the pod as from the main instance
			for link, content := range map[string]string{
				web(c2, "new.txt"):  "/blame/commit/" + c1 + "/old.txt", // the commit before, under its old name
				web(c3, "new.txt"):  "?bypass-blame-ignore=true",
				web(c4, "new.txt"):  "ui error message",
				web(c1, "long.txt"): strings.Repeat("x", 4000),
				web(c2, "crlf.txt"): `<span class="nx">B</span>`, // highlighted as Go, by its attribute
				web(c1, "old.txt"):  "with a body",
				web(c1, "dir"):      "404",
				apiBlame("new.txt", "ref="+c2+"&from=2&to=2"):                          `"lines":["TWO"]`,
				apiBlame("crlf.txt", "ref="+c2):                                        `"B\r"`,
				apiBlame("new.txt", "ref="+c2+"&from=4"):                               "past the end",
				apiBlame("none", "ref="+c2+"&from=x"):                                  "404",
				apiBlame("link", "ref="+c1):                                            "not a file",
				apiBlame("long.txt", "ref="+c1):                                        `"name":"Andr`,
				"api:/api/v1/repos/" + org3.Name + "/opspod/api256/-/blame/README.md?": `"total_lines":`,
			} {
				assert.Contains(t, get(link), content, link)
			}
			takeOps()

			t.Run("too large", func(t *testing.T) {
				defer test.MockVariableValue(&setting.UI.MaxDisplayFileSize, 5)()
				for _, link := range []string{web(c2, "new.txt"), apiBlame("new.txt", "ref="+c2)} {
					restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
					want := get(link)
					restore()
					assert.Regexp(t, "(?i)too large", want)
					assert.Equal(t, want, get(link), link)
					assert.Equal(t, []string{"blame "}, blames(), link)
				}
			})

			t.Run("IDs of other objects where a commit is expected", func(t *testing.T) {
				for _, id := range []string{tree, blob, tag, c2} {
					opts := git.BlameOptions{MaxSize: 1 << 20}
					pod, podErr := files_service.Blame(ctx, repo, gitRepo, id, "new.txt", opts)
					restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
					here, hereErr := files_service.Blame(ctx, repo, gitRepo, id, "new.txt", opts)
					restore()
					assert.Equal(t, hereErr == nil, podErr == nil, id)
					assert.Equal(t, git.IsErrNotExist(hereErr), git.IsErrNotExist(podErr), "%s: %v, %v", id, hereErr, podErr)
					if hereErr == nil {
						assert.Equal(t, here.Porcelain, pod.Porcelain, id)
					}
				}
				takeOps()
			})

			t.Run("permissions before the pod", func(t *testing.T) {
				reader := loginUser(t, "user5")
				readerToken := getTokenForLoggedInUser(t, reader, auth_model.AccessTokenScopeReadRepository)
				MakeRequest(t, NewRequest(t, "GET", web(c2, "new.txt")), http.StatusNotFound)
				reader.MakeRequest(t, NewRequest(t, "GET", web(c2, "new.txt")), http.StatusNotFound)
				// a member who reads only the issues (after the first subtest) is refused, anyone else doesn't see it
				resp := MakeRequest(t, NewRequest(t, "GET", apiRepo+"/blame/new.txt?ref="+c2).AddTokenAuth(readerToken), NoExpectedStatus)
				assert.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, resp.Code)
				assert.Empty(t, blames())
			})

			t.Run("a page never wakes the pods", func(t *testing.T) {
				kube := &scaleKube{}
				defer test.MockVariableValue(&gitpods.Kube, gitpods.Client(kube))()
				_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
				require.NoError(t, err)
				defer func() {
					_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodReady, repo_model.GitPodScaledToZero)
					require.NoError(t, err)
				}()
				for _, link := range []string{web(c2, "new.txt"), apiBlame("new.txt", "ref="+c2)} {
					restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
					want := get(link)
					restore()
					assert.Equal(t, want, get(link), link)
				}
				assert.Empty(t, kube.scaled(), "not woken")
				assert.Empty(t, blames(), "blamed in the main instance")
			})
		})

		t.Run("file APIs without the repository on the main instance", func(t *testing.T) {
			head, err := gitRepo.GetBranchCommitID("main")
			require.NoError(t, err)
			var readme api.ContentsResponse
			DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", apiRepo+"/contents/README.md").AddTokenAuth(token), http.StatusOK), &readme)
			get := func(link string) string {
				resp := MakeRequest(t, NewRequest(t, "GET", apiRepo+link).AddTokenAuth(token), NoExpectedStatus)
				return fmt.Sprintf("%d %s", resp.Code, resp.Body.String())
			}
			mcpRepo := strings.TrimPrefix(webRepo, "/")
			tools := func() string {
				s := mcpSession(t, "Bearer "+token)
				list, errText := mcpCall(t, s, "git_tree_list", map[string]any{"repo": mcpRepo, "path": "dir", "ref": "main"})
				require.Empty(t, errText)
				file, errText := mcpCall(t, s, "git_file_read", map[string]any{"repo": mcpRepo, "path": "README.md"})
				require.Empty(t, errText)
				return fmt.Sprint(list, file)
			}

			// the requests whose commit the database knows, with the operations of each
			calls := map[string]int{
				"/raw/README.md": 1, "/raw/README.md?ref=main": 1, "/raw/README.md?ref=v1/final": 1, "/raw/README.md?ref=" + head: 1,
				"/raw/main/README.md": 1, "/raw/v1/final/README.md": 1, "/raw/HEAD/README.md": 1,
				"/raw/dir/none.txt": 1, "/media/README.md?ref=main": 1, "/editorconfig/tabs.go?ref=main": 1,
				"/contents": 1, "/contents/README.md?ref=main": 1, "/contents/dir?ref=v1/final": 1, "/contents/README.md?ref=" + head: 1,
				"/git/trees/main?recursive=true": 1, "/git/trees/" + head: 1, "/git/blobs/" + readme.SHA: 1, "/git/blobs?shas=" + readme.SHA: 1,
				"/file-contents?path=README.md&path=dir&path=none": 3, "/file-contents?path=README.md&ref=v1/final": 1,
				// a full commit ID is taken as it is: the pod says that no commit has it
				"/raw/README.md?ref=" + strings.Repeat("1", 40): 1, "/contents/README.md?ref=" + strings.Repeat("1", 40): 2,
				"/git/trees/" + strings.Repeat("1", 40):                1,
				"/editorconfig/tabs.go?ref=" + strings.Repeat("1", 40): 1,
				// a path that isn't in a commit given by its ID: one more operation tells that the commit exists
				"/contents/none?ref=" + head: 2,
			}
			// the refs the database doesn't have are found in the repository, and so is a commit ID where the answer
			// names the commit (the ID may be an annotated tag's) or where the path may start with it
			unknown := []string{
				"/file-contents?path=dir&ref=" + head, "/file-contents?path=none&path=nil&path=README.md&ref=" + head,
				"/file-contents?path=README.md&ref=" + strings.Repeat("1", 40), "/raw/" + head + "/README.md",
				"/raw/" + strings.Repeat("1", 40) + "/README.md",
				"/raw/" + strings.ToUpper(head) + "/README.md", "/media/" + strings.ToUpper(head) + "/README.md",
				"/raw/README.md?ref=" + head[:10], "/raw/README.md?ref=none", "/raw/README.md?ref=main~0", "/contents/README.md?ref=" + head[:10],
				"/contents/README.md?ref=none", "/contents/README.md?ref=refs/heads/main", "/git/trees/" + head[:10], "/git/trees/none",
				"/file-contents?path=README.md&ref=" + head[:10], "/file-contents?path=README.md&ref=none",
			}
			with := map[string]string{}
			for link := range calls {
				with[link] = get(link)
			}
			for _, link := range unknown {
				with[link] = get(link)
			}
			for link, status := range map[string]string{
				"/raw/README.md": "200", "/raw/HEAD/README.md": "200", "/raw/v1/final/README.md": "200", "/raw/dir/none.txt": "404",
				"/contents/dir?ref=v1/final": "200", "/git/trees/" + head: "200", "/file-contents?path=dir&ref=" + head: "200",
				"/raw/README.md?ref=" + strings.Repeat("1", 40): "404", "/contents/README.md?ref=" + strings.Repeat("1", 40): "404",
				"/git/trees/" + strings.Repeat("1", 40): "400", "/file-contents?path=README.md&ref=" + strings.Repeat("1", 40): "404",
				"/raw/README.md?ref=" + head[:10]: "200", "/raw/README.md?ref=none": "404", "/contents/README.md?ref=refs/heads/main": "200",
				"/git/trees/none": "400", "/file-contents?path=README.md&ref=" + head[:10]: "200",
			} {
				assert.Equal(t, status, with[link][:3], link)
			}
			withTools := tools()
			archives := map[string]string{}
			for _, link := range []string{"/archive/main.zip", "/archive/v1/final.tar.gz", "/archive/" + head[:10] + ".zip", "/zipball/main"} {
				archives[link] = get(link)
				assert.Equal(t, "200", archives[link][:3], link)
			}

			// an ID of something else than a commit where a commit is expected: the answer of the lookup, as with pods off
			writeToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/tags", &api.CreateTagOption{TagName: "annotated", Target: "main", Message: "with a message"}).AddTokenAuth(writeToken), http.StatusCreated)
			tagID, _, err := git.NewCommand(ctx, "rev-parse", "refs/tags/annotated").RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
			require.NoError(t, err)
			tagID = strings.TrimSpace(tagID)
			require.NotEqual(t, head, tagID)
			headCommit, err := gitRepo.GetCommit(head)
			require.NoError(t, err)
			page := func(link string) string {
				resp := session.MakeRequest(t, NewRequest(t, "GET", webRepo+link), NoExpectedStatus)
				return fmt.Sprintf("%d %s", resp.Code, regexp.MustCompile(`(?s)<footer.*|csrf[^\n]*|data-(?:url|id|seconds)="[^"]*"`).ReplaceAllString(resp.Body.String(), ""))
			}
			for _, id := range []string{headCommit.Tree.ID.String(), readme.SHA, tagID} {
				for _, link := range []string{
					"/raw/README.md?ref=" + id, "/raw/" + id + "/README.md", "/media/README.md?ref=" + id, "/editorconfig/tabs.go?ref=" + id,
					"/contents?ref=" + id, "/contents/README.md?ref=" + id, "/contents/none?ref=" + id, "/git/trees/" + id,
					"/file-contents?path=README.md&ref=" + id, "/file-contents?path=none&ref=" + id,
				} {
					require.NoError(t, cache.GetCache().Flush())
					restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
					want := get(link)
					restore()
					require.NoError(t, cache.GetCache().Flush())
					assert.Equal(t, want, get(link), link)
				}
				for _, link := range []string{
					"/src/commit/" + id, "/src/commit/" + id + "/README.md", "/src/commit/" + id + "/dir", "/raw/commit/" + id + "/README.md",
					"/media/commit/" + id + "/README.md", "/render/commit/" + id + "/README.md", "/tree-list/commit/" + id, "/lastcommit/" + id + "/dir",
				} {
					require.NoError(t, cache.GetCache().Flush())
					restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
					want := page(link)
					restore()
					require.NoError(t, cache.GetCache().Flush())
					assert.Equal(t, want, page(link), link)
				}
			}

			// permissions before the database's commit, the pod and the cache, which the requests above filled: nobody
			// without the code gets an answer, whatever the ref is
			readerToken := getTokenForLoggedInUser(t, loginUser(t, "user5"), auth_model.AccessTokenScopeReadRepository)
			takeOps()
			for link := range with {
				MakeRequest(t, NewRequest(t, "GET", apiRepo+link), http.StatusNotFound)
				MakeRequest(t, NewRequest(t, "GET", apiRepo+link).AddTokenAuth(readerToken), http.StatusForbidden) // reads only the issues
			}
			assert.Empty(t, takeOps())

			// no pod that answers, a pod that dies midway, a pod that sleeps and pods off: the same answers
			kube := &scaleKube{}
			restoreKube := test.MockVariableValue(&gitpods.Kube, gitpods.Client(kube))
			for name, set := range map[string]func() func(){
				"pod down": func() func() {
					return test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })
				},
				"pod dies": func() func() {
					dying := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						handler.ServeHTTP(&dyingWriter{ResponseWriter: w, left: 30}, r)
					}))
					restore := test.MockVariableValue(&gitpod.Address, func(string) string { return dying.URL })
					return func() { restore(); dying.Close() }
				},
				"pod sleeps": func() func() {
					_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
					require.NoError(t, err)
					return func() {
						_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodReady, repo_model.GitPodScaledToZero)
						require.NoError(t, err)
					}
				},
				"pods off": func() func() { return test.MockVariableValue(&setting.GitPods.Enabled, false) },
			} {
				restore := set()
				require.NoError(t, cache.GetCache().Flush())
				takeOps()
				for link, answer := range with {
					assert.Equal(t, answer, get(link), "%s: %s", name, link)
				}
				assert.Equal(t, withTools, tools(), name)
				if name == "pod sleeps" || name == "pods off" {
					assert.Empty(t, takeOps(), name)
				}
				restore()
			}
			assert.Empty(t, kube.scaled(), "not woken")
			restoreKube()
			takeOps()

			// the pod has the repository only while it answers, the main instance never
			away := repo.RepoPath() + ".pod"
			require.NoError(t, os.Rename(repo.RepoPath(), away))
			inPod = func(serve func()) {
				require.NoError(t, os.Rename(away, repo.RepoPath()))
				defer func() { require.NoError(t, os.Rename(repo.RepoPath(), away)) }()
				serve()
			}
			defer func() {
				inPod = func(serve func()) { serve() }
				require.NoError(t, os.Rename(away, repo.RepoPath()))
			}()
			for _, fill := range []bool{true, false} {
				if !fill {
					require.NoError(t, cache.GetCache().Flush())
				}
				for link, n := range calls {
					takeOps()
					assert.Equal(t, with[link], get(link), "%s (filled cache: %v)", link, fill)
					assert.LessOrEqual(t, len(takeOps()), n, link)
				}
				assert.Equal(t, withTools, tools())
			}
			// an archive that is built already is found by the commit of its branch or tag
			for _, link := range []string{"/archive/main.zip", "/archive/v1/final.tar.gz", "/zipball/main"} {
				assert.Equal(t, archives[link], get(link), link)
			}
			// what the database doesn't know is found in the repository: without it, there is no answer
			for _, link := range unknown {
				status := "500"
				if strings.HasPrefix(link, "/git/trees/") {
					status = "400" // its answer to any lookup that fails
				}
				assert.Equal(t, status, get(link)[:3], link)
			}
			assert.Equal(t, "500", get("/archive/" + head[:10] + ".zip")[:3])
			takeOps()
		})

		t.Run("commit lists", func(t *testing.T) {
			// a history with a second author, a rename, a side branch and its merge, and a message that names a commit
			index := filepath.Join(t.TempDir(), "index")
			plumb := func(stdin, author string, args ...string) string {
				cmd := exec.Command("git", args...)
				cmd.Dir = gitRepo.Path
				cmd.Stdin = strings.NewReader(stdin)
				cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index, "GIT_AUTHOR_NAME="+author, "GIT_AUTHOR_EMAIL="+author+"@example.com",
					"GIT_COMMITTER_NAME=c", "GIT_COMMITTER_EMAIL=c@example.com")
				out, err := cmd.Output()
				require.NoError(t, err, args)
				return strings.TrimSpace(string(out))
			}
			commit := func(author, message string, parents []string, files ...string) string {
				for i := 0; i < len(files); i += 2 {
					if files[i+1] == "-" {
						plumb("0 "+strings.Repeat("0", 40)+"\t"+files[i]+"\n", author, "update-index", "--index-info")
						continue
					}
					plumb("", author, "update-index", "--add", "--cacheinfo", "100644,"+plumb(files[i+1], author, "hash-object", "-w", "--stdin")+","+files[i])
				}
				args := []string{"commit-tree", plumb("", author, "write-tree")}
				for _, parent := range parents {
					args = append(args, "-p", parent)
				}
				return plumb(message, author, args...)
			}
			plumb("", "a", "read-tree", "--empty")
			content := strings.Repeat("a line of the file\n", 20)
			h1 := commit("a", "first: add files as in "+sha[:10]+"\n\nand not in 1234567\n", nil, "a.txt", content, "dir/b.txt", "b\n")
			h2 := commit("other", "second change", []string{h1}, "a.txt", content+"two\n")
			h3 := commit("a", "rename a to c", []string{h2}, "a.txt", "-", "c.txt", content+"two\n")
			h4 := commit("a", "fourth: fix c", []string{h3}, "c.txt", content+"two\nfour\n")
			plumb("", "a", "read-tree", h2)
			s1 := commit("other", "side work", []string{h2}, "side.txt", "side\n")
			plumb("", "a", "read-tree", h4)
			h5 := commit("a", "Merge side", []string{h4, s1}, "side.txt", "side\n")
			h6 := commit("a", "sixth", []string{h5}, "dir/b.txt", "b\nsix\n")
			tree := plumb("", "a", "rev-parse", h6+"^{tree}")
			blob := plumb("", "a", "rev-parse", h6+":c.txt")

			writeToken := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/branches", &api.CreateBranchRepoOption{BranchName: "hist", OldRefName: h6}).AddTokenAuth(writeToken), http.StatusCreated)
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiRepo+"/tags", &api.CreateTagOption{TagName: "histtag", Target: "hist", Message: "annotated"}).AddTokenAuth(writeToken), http.StatusCreated)
			tag := plumb("", "a", "rev-parse", "refs/tags/histtag")
			require.NotEqual(t, h6, tag)
			require.NoError(t, cache.GetCache().Flush())

			web := func(ref, rest string) string { return webRepo + "/commits/" + ref + rest }
			apiCommits := func(query string) string { return "api:" + apiRepo + "/commits?" + query }
			// the number of calls to the pod of each request; those not named make one
			calls := map[string]int{
				// the database doesn't know the ref: the main instance looks it up and lists what it finds
				web("branch/nope", ""): 0, web("tag/nope", ""): 0, apiCommits("sha=nope"): 0, apiCommits("sha=nope&path=c.txt"): 0,
				apiCommits("sha=hist&not=nope"): 0, apiCommits("sha=hist&path=c.txt&follow=true&not=main"): 0, apiCommits("sha=nope&path=c.txt&follow=true"): 0,
				apiCommits("sha=" + tree): 1, apiCommits("sha=" + blob): 1,
				// the ID of a tree or a blob: no commit with a path, left out of nothing as `not`
				apiCommits("sha=" + tree + "&path=c.txt"): 1, apiCommits("sha=" + blob + "&path=c.txt"): 1,
				apiCommits("sha=hist&not=" + tree): 1, apiCommits("sha=hist&not=" + blob): 1, apiCommits("sha=hist&path=c.txt&not=" + tree): 1,
				apiCommits("sha=hist&not=" + strings.Repeat("1", 40)): 1,
				// what no operation takes is listed here: a path that isn't clean, a page of more than 1000 commits
				// and a path with pathspec magic; one with a wildcard is a pathspec as before
				apiCommits("sha=hist&path=dir/"): 0, web("branch/hist", "?limit=1001"): 0, apiCommits("sha=hist&path=:(glob)**/b.txt"): 0,
				apiCommits("sha=hist&path=*.txt"): 1,
				// the old form of the link, whose ref the repository tells from the path, and a search for nothing
				web("hist", ""): 0, web("branch/hist", "/search"): 0,
			}
			links := []string{
				web("branch/hist", ""), web("branch/hist", "?page=2&limit=2"), web("branch/hist", "?limit=3"), web("branch/hist", "?page=99"),
				web("tag/histtag", ""), web("commit/"+h6, ""), web("commit/"+h4, "?limit=2"), web("branch/main", ""),
				web("commit/"+h6[:10], ""), web("commit/"+strings.Repeat("1", 40), ""), web("commit/"+tree, ""), web("commit/"+blob, ""), web("commit/"+tag, ""),
				web("branch/hist", "/c.txt"), web("branch/hist", "/dir/b.txt"), web("branch/hist", "/dir"), web("branch/hist", "/none"),
				web("commit/"+h3, "/a.txt"), web("commit/"+h2, "/a.txt"), web("tag/histtag", "/side.txt"),
				web("branch/hist", "/search?q=second"), web("branch/hist", "/search?q=author:other"), web("branch/hist", "/search?q=none-such"),
				web("branch/hist", "/search?q="+h2), web("branch/main", "/search?q=side&all=true"), web("branch/main", "/search?q=side"),
				web("branch/hist", "/search?q=fix+c"), web("branch/hist", "/search?q=after:2000-01-01+sixth"),
				apiCommits(""), apiCommits("sha=hist"), apiCommits("sha=hist&limit=2&page=2"), apiCommits("sha=hist&page=99"), apiCommits("sha=" + h6),
				apiCommits("sha=histtag"), apiCommits("sha=" + tag), apiCommits("sha=" + h6[:10]), apiCommits("sha=" + strings.Repeat("1", 40)),
				apiCommits("sha=hist&stat=false&files=false&verification=false"), apiCommits("sha=hist&not=" + h4), apiCommits("sha=hist&not=main"),
				apiCommits("sha=hist&path=c.txt"), apiCommits("sha=hist&path=dir/b.txt&limit=1"), apiCommits("sha=hist&path=dir"), apiCommits("sha=hist&path=none"),
				apiCommits("path=README.md"), apiCommits("sha=hist&path=c.txt&not=" + h3), apiCommits("sha=" + strings.Repeat("1", 40) + "&path=c.txt"),
				apiCommits("sha=hist&path=c.txt&follow=true"), apiCommits("sha=hist&path=c.txt&follow=true&limit=1&page=2"),
				apiCommits("sha=hist&path=none&follow=true"), apiCommits("sha=" + strings.Repeat("1", 40) + "&path=c.txt&follow=true"),
			}
			for link := range calls {
				links = append(links, link)
			}

			// what the page and the API answer, apart from what differs between two requests
			get := func(link string) string {
				if apiLink, ok := strings.CutPrefix(link, "api:"); ok {
					resp := MakeRequest(t, NewRequest(t, "GET", apiLink).AddTokenAuth(token), NoExpectedStatus)
					var commits []*api.Commit
					if resp.Code == http.StatusOK { // the files of a commit come in no order
						DecodeJSON(t, resp, &commits)
						for _, c := range commits {
							slices.SortFunc(c.Files, func(a, b *api.CommitAffectedFiles) int { return strings.Compare(a.Filename, b.Filename) })
						}
						body, err := json.Marshal(commits)
						require.NoError(t, err)
						return fmt.Sprint(resp.Code, " ", resp.Header().Get("X-Total"), " ", resp.Header().Get("X-HasMore"), " ", resp.Header().Get("Link"), " ", string(body))
					}
					return fmt.Sprint(resp.Code, " ", resp.Body.String())
				}
				resp := session.MakeRequest(t, NewRequest(t, "GET", link), NoExpectedStatus)
				if resp.Code != http.StatusOK {
					return fmt.Sprint(resp.Code, " ", resp.Header().Get("Location"))
				}
				var page strings.Builder
				NewHTMLParser(t, resp.Body).Find(".page-content .repository-menu a.item, .page-content h4.commits-table, #commits-table, .page-content .ui.bottom.attached.header, .page-content .pagination").Each(func(_ int, s *goquery.Selection) {
					html, err := goquery.OuterHtml(s)
					require.NoError(t, err)
					page.WriteString(html)
				})
				require.NotZero(t, page.Len(), link)
				return page.String()
			}
			lists := func() []string {
				var got []string
				for _, op := range takeOps() {
					if op != "paths " { // the settings files of the page, with an empty cache
						got = append(got, op)
					}
				}
				return got
			}
			dying := func(after int) func() {
				pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					handler.ServeHTTP(&dyingWriter{ResponseWriter: w, left: after}, r)
				}))
				restore := test.MockVariableValue(&gitpod.Address, func(string) string { return pod.URL })
				return func() { restore(); pod.Close() }
			}
			takeOps()
			for _, link := range links {
				restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
				want := get(link)
				restore()
				require.Empty(t, takeOps(), link)

				// with nothing in the cache, so the pod also counts the commits of the page's ref
				require.NoError(t, cache.GetCache().Flush())
				assert.Equal(t, want, get(link), "with a pod: %s", link)
				want1 := 1
				if n, ok := calls[link]; ok {
					want1 = n
				}
				assert.Len(t, lists(), want1, "calls to the pod: %s", link)
				assert.Equal(t, want, get(link), "with a pod, again: %s", link)
				assert.Len(t, lists(), want1, "calls to the pod, again: %s", link)

				restore = test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })
				assert.Equal(t, want, get(link), "pod down: %s", link)
				restore()
				for _, after := range []int{20, 600, 5000} {
					restore = dying(after)
					assert.Equal(t, want, get(link), "pod dies after %d bytes: %s", after, link)
					restore()
				}
				takeOps()
			}

			// what the answers must show, from the pod as from the main instance
			for link, content := range map[string]string{
				web("branch/hist", ""):                                           "/commit/" + sha[:10] + `"`, // the commit a message names is a link
				web("branch/hist", "?page=2&limit=2"):                            "fourth: fix c",
				web("branch/hist", "/c.txt"):                                     "/commits/commit/" + h3 + "/a.txt", // the history goes on under the old name
				web("branch/hist", "/none"):                                      "404",
				web("branch/hist", "/search?q=author:other"):                     "side work",
				web("branch/main", "/search?q=side&all=true"):                    "side work",
				web("commit/"+strings.Repeat("1", 40), ""):                       "404",
				web("branch/hist", "/search"):                                    "303",
				apiCommits("sha=hist&limit=2&page=2"):                            `"message":"fourth: fix c`,
				apiCommits("sha=hist&path=c.txt"):                                "200 2 ",
				apiCommits("sha=hist&path=c.txt&follow=true"):                    `"message":"first: add files as in`,
				apiCommits("sha=hist&not=" + h4):                                 "200 3 ",
				apiCommits("sha=hist&path=none"):                                 "404",
				apiCommits("sha=" + tree + "&path=c.txt"):                        "404",
				apiCommits("sha=" + blob + "&path=c.txt"):                        "404",
				apiCommits("sha=hist&not=" + tree):                               "200 7 ",
				apiCommits("sha=hist&not=" + blob):                               "200 7 ",
				apiCommits("sha=" + strings.Repeat("1", 40)):                     "404 null",
				apiCommits("sha=hist"):                                           `{"filename":"dir/b.txt","status":"modified"}`,
				apiCommits("sha=hist&stat=false&files=false&verification=false"): `"files":null`,
			} {
				assert.Contains(t, get(link), content, link)
			}
			takeOps()

			t.Run("permissions before the pod", func(t *testing.T) {
				reader := loginUser(t, "user5")
				readerToken := getTokenForLoggedInUser(t, reader, auth_model.AccessTokenScopeReadRepository)
				for _, link := range []string{web("branch/hist", ""), web("branch/hist", "/c.txt"), web("branch/hist", "/search?q=second")} {
					MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)
					reader.MakeRequest(t, NewRequest(t, "GET", link), http.StatusNotFound)
				}
				// a member who reads only the issues (after the first subtest) is refused, anyone else doesn't see it
				resp := MakeRequest(t, NewRequest(t, "GET", apiRepo+"/commits?sha=hist").AddTokenAuth(readerToken), NoExpectedStatus)
				assert.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, resp.Code)
				assert.Empty(t, lists())
			})

			t.Run("a page never wakes the pods", func(t *testing.T) {
				kube := &scaleKube{}
				defer test.MockVariableValue(&gitpods.Kube, gitpods.Client(kube))()
				_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
				require.NoError(t, err)
				defer func() {
					_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodReady, repo_model.GitPodScaledToZero)
					require.NoError(t, err)
				}()
				for _, link := range []string{web("branch/hist", ""), web("branch/hist", "/c.txt"), web("branch/hist", "/search?q=second"), apiCommits("sha=hist")} {
					restore := test.MockVariableValue(&setting.GitPods.Enabled, false)
					want := get(link)
					restore()
					assert.Equal(t, want, get(link), link)
				}
				assert.Empty(t, kube.scaled(), "not woken")
				assert.Empty(t, lists(), "listed in the main instance")
			})

			t.Run("without the repository on the main instance", func(t *testing.T) {
				// the pod reads a copy; the main instance has nothing at the repository's path
				away := repo.RepoPath() + ".away"
				for _, link := range []string{
					web("branch/hist", ""), web("tag/histtag", ""), web("commit/"+h4, "?limit=2"), web("branch/hist", "/c.txt"),
					web("branch/hist", "/search?q=second"), apiCommits("sha=hist"), apiCommits(""), apiCommits("sha=histtag&path=c.txt"),
					apiCommits("sha=hist&not=main"), apiCommits("sha=hist&path=c.txt&follow=true"),
				} {
					want := get(link)
					takeOps()
					require.NoError(t, cache.GetCache().Flush())
					require.NoError(t, os.Rename(repo.RepoPath(), away))
					inPod = func(serve func()) {
						require.NoError(t, os.Rename(away, repo.RepoPath()))
						defer func() { require.NoError(t, os.Rename(repo.RepoPath(), away)) }()
						serve()
					}
					got := get(link)
					inPod = func(serve func()) { serve() }
					require.NoError(t, os.Rename(away, repo.RepoPath()))
					assert.Equal(t, want, got, link)
					assert.Len(t, lists(), 1, link)
				}
			})
		})

		t.Run("pod down: the main instance runs it", func(t *testing.T) {
			defer test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })()
			want := local(func(b *bytes.Buffer) error { return git.GetRawDiff(gitRepo, sha, git.RawDiffPatch, b) })
			resp := session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/commit/"+sha+".patch"), http.StatusOK)
			assert.Equal(t, want, resp.Body.Bytes())
		})

		t.Run("git pods off", func(t *testing.T) {
			defer test.MockVariableValue(&setting.GitPods.Enabled, false)()
			session.MakeRequest(t, NewRequest(t, "GET", webRepo+"/commit/"+sha+".diff"), http.StatusOK)
			assert.Empty(t, takeOps())
		})
	})
}

// dyingWriter breaks the connection after left bytes.
type dyingWriter struct {
	http.ResponseWriter
	left int
}

func (w *dyingWriter) Write(p []byte) (int, error) {
	if w.left -= len(p); w.left < 0 {
		panic(http.ErrAbortHandler)
	}
	return w.ResponseWriter.Write(p)
}

func (w *dyingWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
