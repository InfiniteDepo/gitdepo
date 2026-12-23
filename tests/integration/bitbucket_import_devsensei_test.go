// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitrepo"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/services/migrations"
	"forgejo.org/services/migrations/allowlist"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBitbucketImportDevSensei imports repositories with a devsensei.yaml: the converted rules file is committed on the
// default branch, or proposed in a pull request when the branch is protected, and a repository with a rules file keeps
// it. The report lists what the conversion couldn't map, without the e-mail addresses of the file.
func TestBitbucketImportDevSensei(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowLocalNetworks, true, func() { require.NoError(t, allowlist.Init()) })()
		defer test.MockVariableValueWithReset(&setting.Migrations.AllowUnencrypted, true, func() { require.NoError(t, allowlist.Init()) })()
		ctx := t.Context()
		server := newBitbucketMock(t, map[string]string{"DSA": "Devsensei A", "DSB": "Devsensei B"},
			map[string][]string{"DSA": {"api", "web"}, "DSB": {"svc"}})
		defer server.Close()

		// commit adds files (path → content) on top of master in a bare repository
		commit := func(bare string, files map[string]string) {
			t.Helper()
			run := func(stdin string, args ...string) string {
				cmd := exec.Command("git", append([]string{"-C", bare, "-c", "user.name=bb", "-c", "user.email=bb@example.com"}, args...)...)
				cmd.Stdin = strings.NewReader(stdin)
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				return strings.TrimSpace(string(out))
			}
			index := filepath.Join(t.TempDir(), "index")
			env := func(args ...string) string {
				cmd := exec.Command("git", append([]string{"-C", bare}, args...)...)
				cmd.Env = append(cmd.Environ(), "GIT_INDEX_FILE="+index)
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				return strings.TrimSpace(string(out))
			}
			env("read-tree", "master")
			for path, content := range files {
				env("update-index", "--add", "--cacheinfo", "100644,"+run(content, "hash-object", "-w", "--stdin")+","+path)
			}
			head := run("", "commit-tree", env("write-tree"), "-p", "master", "-m", "add files")
			run("", "update-ref", "refs/heads/master", head)
			run("", "update-server-info")
		}
		const devsensei = `workflows:
  - name: main
    conditions: ["destination = 'master'"]
    custom-attributes:
      custom-groups: {web: ["user4@example.com", "nobody@example.com", "@user5"]}
    merge-checks: [{minimum-approvals: 2}, no-open-tasks, {team-approval: {teams: all}}]
    actions:
      - add-reviewers: {members: ["@@web"]}
      - add-comment: {text: hi}
`
		const ownRules = "version: 1\nbranches: []\n"
		// web is served from a copy that also has a rules file
		withRules := filepath.Join(t.TempDir(), "web.git")
		out, err := exec.Command("git", "clone", "--bare", server.bare, withRules).CombinedOutput()
		require.NoError(t, err, string(out))
		commit(server.bare, map[string]string{git_model.DevSenseiPath: devsensei})
		commit(withRules, map[string]string{git_model.DevSenseiPath: devsensei, git_model.RulesFilePath: ownRules})
		hook := func(w http.ResponseWriter, r *http.Request, slug string) bool {
			if slug != "web" {
				return false
			}
			_, rest, _ := strings.Cut(r.URL.Path, "/web.git")
			r.URL.Path = rest
			http.FileServer(http.Dir(withRules)).ServeHTTP(w, r)
			return true
		}
		server.gitHook.Store(&hook)

		org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		run := func(t *testing.T, project string) *migrations.BitbucketImportReport {
			t.Helper()
			report, err := migrations.ImportBitbucket(ctx, "user2", org.Name, migrations.BitbucketImportOptions{Server: server.URL, Token: bitbucketTestToken, Projects: []string{project}})
			require.NoError(t, err)
			require.False(t, report.Blocked)
			b, err := json.Marshal(report)
			require.NoError(t, err)
			assert.NotContains(t, string(b), "@example.com", "the report never shows e-mail addresses")
			return report
		}
		readFile := func(t *testing.T, repo *repo_model.Repository, branch, path string) (string, bool) {
			t.Helper()
			gitRepo, err := gitrepo.OpenRepository(ctx, repo)
			require.NoError(t, err)
			defer gitRepo.Close()
			c, err := gitRepo.GetBranchCommit(branch)
			require.NoError(t, err)
			blob, err := c.Tree.GetBlobByPath(path)
			if git.IsErrNotExist(err) {
				return "", false
			}
			require.NoError(t, err)
			rd, _, err := blob.NewReader(1 << 20)
			require.NoError(t, err)
			defer rd.Close()
			content, err := io.ReadAll(rd)
			require.NoError(t, err)
			return string(content), true
		}
		repoIn := func(t *testing.T, project, name string) *repo_model.Repository {
			t.Helper()
			repo, err := repo_model.GetRepositoryByPath(ctx, org.ID, project, name)
			require.NoError(t, err)
			return repo
		}
		notes := func(report *migrations.BitbucketImportReport, bitbucket string) (out []string) {
			for _, item := range report.Items {
				if item.Kind == "devsensei" && item.Bitbucket == bitbucket {
					out = append(out, item.Status+" "+item.Name+": "+item.Reason)
				}
			}
			return out
		}

		t.Run("proposed in a pull request, never committed on the default branch", func(t *testing.T) {
			report := run(t, "DSA")
			api := repoIn(t, "devsensei-a", "api")
			it := findBitbucketItem(t, report, "rules_file", "DSA/api/devsensei.yaml", "")
			assert.Equal(t, migrations.BitbucketPartial, it.Status)
			assert.Equal(t, "org3/devsensei-a/api/.gitdepo/rules.yaml", it.Name)
			assert.Equal(t, "pull request #1 from gitdepo/devsensei-rules; the parts of devsensei.yaml not mapped exactly are listed below and at the top of the file", it.Reason)
			assert.Equal(t, []string{
				"skipped custom-groups.web: not mapped: <e-mail>: no user has this e-mail address; put the user's name instead",
				"skipped workflows[0] (main).merge-checks[2].team-approval: not mapped: the rules file has no team approval",
				"skipped workflows[0] (main).actions[1].add-comment: not mapped: the rules file has no add-comment",
			}, notes(report, "DSA/api/devsensei.yaml"))

			_, ok := readFile(t, api, "master", git_model.RulesFilePath)
			assert.False(t, ok, "the import adds Bitbucket's branch restrictions only later: the default branch is never committed on")
			pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: api.ID, HeadBranch: "gitdepo/devsensei-rules"})
			assert.Equal(t, "master", pr.BaseBranch)
			content, ok := readFile(t, api, "gitdepo/devsensei-rules", git_model.RulesFilePath)
			require.True(t, ok)
			f, problems := git_model.ParseRulesFile([]byte(content))
			require.Empty(t, problems)
			assert.Equal(t, map[string][]string{"web": {"@user4", "@user5"}}, f.Groups, "an address of a user is resolved")
			require.Len(t, f.Branches, 1)
			assert.Equal(t, "master", f.Branches[0].Match)
			assert.EqualValues(t, 2, f.Branches[0].Checks.MinApprovals)
			assert.True(t, f.Branches[0].Checks.TasksResolved)
			require.Len(t, f.DefaultReviewers, 1)
			assert.Equal(t, []string{"@@web"}, f.DefaultReviewers[0].Reviewers)
			assert.Contains(t, content, "# - not mapped: workflows[0] (main).merge-checks[2].team-approval")

			web := repoIn(t, "devsensei-a", "web")
			it = findBitbucketItem(t, report, "rules_file", "DSA/web/devsensei.yaml", "")
			assert.Equal(t, migrations.BitbucketSkipped, it.Status)
			assert.Equal(t, ".gitdepo/rules.yaml is there already: devsensei.yaml was not converted", it.Reason)
			assert.Empty(t, notes(report, "DSA/web/devsensei.yaml"))
			content, ok = readFile(t, web, "master", git_model.RulesFilePath)
			require.True(t, ok)
			assert.Equal(t, ownRules, content, "the repository's own rules file stays")
			unittest.AssertNotExistsBean(t, &issues_model.PullRequest{BaseRepoID: web.ID})

			// a second conversion leaves the open pull request alone
			doer := unittest.AssertExistsAndLoadBean(t, &user_model.User{Name: "user2"})
			items := migrations.ImportBitbucketDevSensei(ctx, doer, api, "DSA/api")
			require.Len(t, items, 1)
			assert.Equal(t, migrations.BitbucketSkipped, items[0].Status)
			assert.Equal(t, "pull request #1 is open: devsensei.yaml was not converted again", items[0].Reason)
			assert.Equal(t, 1, unittest.GetCount(t, &issues_model.PullRequest{BaseRepoID: api.ID}))

			// once it is closed, the branch it leaves behind isn't reused
			_, err := db.GetEngine(ctx).ID(pr.IssueID).Cols("is_closed").Update(&issues_model.Issue{IsClosed: true})
			require.NoError(t, err)
			items = migrations.ImportBitbucketDevSensei(ctx, doer, api, "DSA/api")
			require.NotEmpty(t, items)
			assert.Equal(t, migrations.BitbucketPartial, items[0].Status, items[0].Reason)
			assert.True(t, strings.HasPrefix(items[0].Reason, "pull request #2 from gitdepo/devsensei-rules-2;"), items[0].Reason)
			unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: api.ID, HeadBranch: "gitdepo/devsensei-rules-2", Index: 2})
		})

		t.Run("a pull request into a protected default branch", func(t *testing.T) {
			defer test.MockVariableValue(&setting.Repository.DefaultBranchProtection, true)()
			bumpSettingsRevision(t)
			report := run(t, "DSB")
			svc := repoIn(t, "devsensei-b", "svc")
			pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: svc.ID, HeadBranch: "gitdepo/devsensei-rules"})
			assert.Equal(t, "master", pr.BaseBranch)
			it := findBitbucketItem(t, report, "rules_file", "DSB/svc/devsensei.yaml", "")
			assert.Equal(t, migrations.BitbucketPartial, it.Status)
			assert.True(t, strings.HasPrefix(it.Reason, "pull request #1 from gitdepo/devsensei-rules; the parts"), it.Reason)
			assert.Len(t, notes(report, "DSB/svc/devsensei.yaml"), 3)

			_, ok := readFile(t, svc, "master", git_model.RulesFilePath)
			assert.False(t, ok, "the protected branch is left alone")
			content, ok := readFile(t, svc, "gitdepo/devsensei-rules", git_model.RulesFilePath)
			require.True(t, ok)
			_, problems := git_model.ParseRulesFile([]byte(content))
			require.Empty(t, problems)
		})
	})
}
