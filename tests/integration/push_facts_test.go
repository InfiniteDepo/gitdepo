// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/json"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// usePushFacts makes this instance check pushes from the facts their hooks send ([git_pods] PUSH_FACTS).
func usePushFacts(t *testing.T) {
	t.Cleanup(test.MockVariableValue(&setting.GitPods.Enabled, true))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.PushFacts, true))
}

// The checks of a push decide the same from the hook's facts as from the disk.
func TestPushRulesWithFacts(t *testing.T) {
	usePushFacts(t)
	TestPushRules(t)
}

func TestOrgBranchProtectionPushWithFacts(t *testing.T) {
	usePushFacts(t)
	TestOrgBranchProtectionPush(t)
}

func TestProtectedBranchDeleteForcePushWithFacts(t *testing.T) {
	usePushFacts(t)
	TestProtectedBranchDeleteForcePush(t)
}

// With PUSH_FACTS the main instance checks a push to a branch without reading the repository, and refuses it when the
// facts are missing or about other commits.
func TestPushFactsWithoutDisk(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		usePushFacts(t)
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
		work := t.TempDir()
		t.Run("Clone", doGitClone(work, &url.URL{Scheme: "file", Path: repo.RepoPath()}))
		old := gitHead(t, work)
		commit := func(file, message string) string {
			return pushRuleCommit(t, work, file, file, "user2@example.com", message)
		}
		head := commit("docs/a.txt", "ABC-1 docs")
		gitOutput(t, work, "checkout", "-B", "other", old)
		diverged := commit("docs/b.txt", "ABC-2 docs")

		// the repository's disk is gone for the main instance: the hook alone has the commits, in work
		moved := repo.RepoPath() + ".moved"
		require.NoError(t, os.Rename(repo.RepoPath(), moved))
		defer func() { require.NoError(t, os.Rename(moved, repo.RepoPath())) }()

		setRule := func(t *testing.T, change func(*git_model.ProtectedBranch)) {
			t.Helper()
			rule := unittest.AssertExistsAndLoadBean(t, &git_model.ProtectedBranch{RepoID: 1, RuleName: "master"})
			rule.CanPush, rule.EnableWhitelist = true, false
			rule.RequireSignedCommits, rule.ProtectedFilePatterns, rule.UnprotectedFilePatterns = false, "", ""
			change(rule)
			require.NoError(t, git_model.UpdateProtectBranch(audit_model.WithSystem(t.Context(), "test"), repo, rule, git_model.WhitelistOptions{}))
		}
		if exists, err := git_model.IsBranchProtected(t.Context(), 1, "master"); err != nil || !exists {
			require.NoError(t, err)
			require.NoError(t, git_model.UpdateProtectBranch(audit_model.WithSystem(t.Context(), "test"), repo, &git_model.ProtectedBranch{RepoID: 1, RuleName: "master", CanPush: true}, git_model.WhitelistOptions{}))
		}
		require.NoError(t, git_model.UpsertPushRule(audit_model.WithSystem(t.Context(), "test"), &git_model.PushRule{RepoID: 1, CommitMessageRegex: `^ABC-\d+ `, BannedFilePatterns: "*.exe", MaxFileSizeMB: 1}))
		opts := func(from, to, branch string) private.HookOptions {
			return private.HookOptions{
				OldCommitIDs: []string{from}, NewCommitIDs: []string{to},
				RefFullNames: []git.RefName{git.RefNameFromBranch(branch)}, UserID: 2, UserName: "user2",
			}
		}
		check := func(from, to, branch string) private.ResponseExtra {
			o := opts(from, to, branch)
			o.SendsFacts, o.FactsDir = true, work
			return private.HookPreReceive(t.Context(), 1, o)
		}
		refused := func(t *testing.T, extra private.ResponseExtra, message string) {
			t.Helper()
			require.Error(t, extra.Error)
			assert.Equal(t, http.StatusForbidden, extra.StatusCode)
			assert.Contains(t, extra.UserMsg, message)
		}

		t.Run("Allowed", func(t *testing.T) {
			setRule(t, func(*git_model.ProtectedBranch) {})
			extra := check(old, head, "master")
			require.NoError(t, extra.Error, extra.UserMsg)
		})
		t.Run("ForcePush", func(t *testing.T) {
			refused(t, check(head, diverged, "master"), "branch master is protected from force push")
		})
		t.Run("Files", func(t *testing.T) {
			setRule(t, func(rule *git_model.ProtectedBranch) { rule.ProtectedFilePatterns = "docs/**" })
			refused(t, check(old, head, "master"), "branch master is protected from changing file docs/a.txt")
			setRule(t, func(rule *git_model.ProtectedBranch) { rule.CanPush, rule.UnprotectedFilePatterns = false, "docs/**" })
			extra := check(old, head, "master")
			require.NoError(t, extra.Error, extra.UserMsg)
			setRule(t, func(rule *git_model.ProtectedBranch) { rule.CanPush, rule.UnprotectedFilePatterns = false, "src/**" })
			refused(t, check(old, head, "master"), "Not allowed to push to protected branch master")
		})
		t.Run("Signature", func(t *testing.T) {
			setRule(t, func(rule *git_model.ProtectedBranch) { rule.RequireSignedCommits = true })
			refused(t, check(old, head, "master"), "branch master is protected from unverified commit "+head)
			setRule(t, func(*git_model.ProtectedBranch) {})
		})
		t.Run("PushRule", func(t *testing.T) {
			gitOutput(t, work, "checkout", "--detach", old)
			bad := commit("x.txt", "no ticket")
			refused(t, check(old, bad, "topic"), "push rule: commit "+bad[:10]+": message does not match")
			gitOutput(t, work, "checkout", "--detach", old)
			banned := commit("dir/x.exe", "ABC-3 tool")
			refused(t, check(old, banned, "topic"), `file "dir/x.exe" matches a banned file pattern`)
			gitOutput(t, work, "checkout", "--detach", old)
			large := pushRuleCommit(t, work, "large.bin", strings.Repeat("x", 2<<20), "user2@example.com", "ABC-4 large")
			refused(t, check(old, large, "topic"), `file "large.bin" is 2.0 MB, larger than the 1 MB limit`)
		})

		// what the hook sends decides nothing by itself: no fact, or a fact about other commits, refuses the push
		t.Run("WrongFacts", func(t *testing.T) {
			gitOutput(t, work, "checkout", "--detach", old)
			good := commit("y.txt", "ABC-5 y")
			commits := func(id string) []byte { return []byte(id + "\x00user2@example.com\x00ABC-5 y\n\x00") }
			fact := git.PushFact{Kind: git.PushFactCommits, New: good, Max: 1001}
			files := private.PushFactData{PushFact: git.PushFact{Kind: git.PushFactFiles, New: good, Max: 1000, Sizes: true}}
			sizeless := files
			sizeless.Data = []byte(good + "\x00:000000 100644 " + strings.Repeat("0", 40) + " " + strings.Repeat("a", 40) + " A\x00y.txt\x00\x00")
			other := fact
			other.New = head
			for name, facts := range map[string][]private.PushFactData{
				"another push":         {{PushFact: other, Data: commits(head)}, files},
				"another commit":       {{PushFact: fact, Data: commits(head)}, files},
				"files missing":        {{PushFact: fact, Data: commits(good)}},
				"size missing":         {{PushFact: fact, Data: commits(good)}, sizeless},
				"commits cut short":    {{PushFact: fact, Data: commits(good)[:50]}, files},
				"too large":            {{PushFact: fact, TooLarge: true}, files},
				"only the wrong facts": {files},
			} {
				o := opts(old, good, "topic")
				o.SendsFacts, o.Facts = true, facts
				extra := private.HookPreReceive(t.Context(), 1, o)
				require.Error(t, extra.Error, name)
			}
			extra := check(old, good, "topic")
			require.NoError(t, extra.Error, extra.UserMsg)
		})

		// a hook of a version without facts is checked from the disk, which fails here rather than let the push through
		t.Run("OldHook", func(t *testing.T) {
			extra := private.HookPreReceive(t.Context(), 1, opts(old, head, "master"))
			require.Error(t, extra.Error)
		})
		// and without the setting, facts are ignored
		t.Run("SettingOff", func(t *testing.T) {
			defer test.MockVariableValue(&setting.GitPods.PushFacts, false)()
			require.Error(t, check(old, head, "master").Error)
		})
	})
}

// A push through a Git pod whose hook reaches the main instance only through the pod's relay: the facts travel that way,
// the main instance decides, and a pod killed between the hook's two calls leaves the branch as it was.
func TestGitPodPushFacts(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		group, err := repo_model.CreateRepoGroup(ctx, org3, "podfacts", "")
		require.NoError(t, err)
		repo, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
			Name: "api", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID,
		})
		require.NoError(t, err)
		share := repo.StorageShare
		require.NoError(t, git_model.UpdateProtectBranch(ctx, repo, &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "main", CanPush: true, ProtectedFilePatterns: "secret/**"}, git_model.WhitelistOptions{}))
		require.NoError(t, git_model.UpsertPushRule(ctx, &git_model.PushRule{RepoID: repo.ID, CommitMessageRegex: `^ABC-\d+ `}))

		usePushFacts(t)
		defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("t", 32))()
		defer test.MockVariableValue(&setting.GitPods.MainURL, u.String())()

		// the pod: the git it runs can be killed, as when the pod goes away
		var mu sync.Mutex
		var kill context.CancelFunc // of the push that runs
		handler := gitpod.Handler(share, nil)
		pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			if r.URL.Query().Get("service") == "receive-pack" && r.URL.Query().Get("advertise") != "1" {
				mu.Lock()
				kill = cancel
				mu.Unlock()
			}
			handler.ServeHTTP(w, r.WithContext(ctx))
			if ctx.Err() != nil {
				panic(http.ErrAbortHandler) // the connection breaks, too
			}
		}))
		defer pod.Close()
		defer test.MockVariableValue(&gitpod.Address, func(string) string { return pod.URL })()
		_, err = repo_model.SetGitPodShares(ctx, map[string]string{share: repo_model.GitPodReady})
		require.NoError(t, err)

		// the pod's relay on a socket of its own, and hooks with a configuration that names it, for this repository only
		var calls []string // "ask" and "facts", the calls of the pre-receive hook
		var killAtFacts atomic.Bool
		relay, err := gitpod.HookRelay(share)
		require.NoError(t, err)
		podDir := t.TempDir()
		socket := filepath.Join(podDir, "s")
		listener, err := net.Listen("unix", socket)
		require.NoError(t, err)
		relayServer := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/hook/pre-receive/") {
				body, err := io.ReadAll(r.Body)
				if !assert.NoError(t, err) {
					return
				}
				var opts private.HookOptions
				assert.NoError(t, json.Unmarshal(body, &opts))
				mu.Lock()
				if len(opts.Facts) == 0 {
					calls = append(calls, "ask")
				} else {
					calls = append(calls, "facts")
				}
				stop := kill
				mu.Unlock()
				if len(opts.Facts) > 0 && killAtFacts.Load() {
					stop()
					panic(http.ErrAbortHandler)
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			relay.ServeHTTP(w, r)
		})}
		go func() { _ = relayServer.Serve(listener) }()
		defer relayServer.Close()
		takeCalls := func() []string {
			mu.Lock()
			defer mu.Unlock()
			got := calls
			calls = nil
			return got
		}

		conf, err := os.ReadFile(setting.CustomConf)
		require.NoError(t, err)
		require.Contains(t, string(conf), setting.InternalListenerPath)
		podConf := filepath.Join(podDir, "app.ini")
		require.NoError(t, os.WriteFile(podConf, []byte(strings.ReplaceAll(string(conf), setting.InternalListenerPath, socket)), 0o600))
		hooks := filepath.Join(podDir, "hooks")
		require.NoError(t, os.CopyFS(hooks, os.DirFS(filepath.Join(git.HomeDir(), "hooks"))))
		for _, name := range []string{"pre-receive", "post-receive", "update", "proc-receive"} {
			script := filepath.Join(hooks, name+".d", "gitea")
			content, err := os.ReadFile(script)
			if os.IsNotExist(err) { // proc-receive is one script
				continue
			}
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(script, []byte(strings.ReplaceAll(string(content), setting.CustomConf, podConf)), 0o755))
		}
		gitOutput(t, repo.RepoPath(), "config", "core.hooksPath", hooks)

		repoURL := *u
		repoURL.Path = "/" + org3.Name + "/podfacts/api.git"
		repoURL.User = url.UserPassword(user2.Name, userPassword)
		dst := t.TempDir()
		doGitClone(dst, &repoURL)(t)
		head := func() string { return gitOutput(t, repo.RepoPath(), "rev-parse", "refs/heads/main") }
		start := head()
		push := func(file, message string) (string, string, error) {
			gitOutput(t, dst, "reset", "--hard", start)
			sha := pushRuleCommit(t, dst, file, file, "user2@example.com", message)
			_, stderr, err := git.NewCommand(t.Context(), "push", "origin", "HEAD:main").RunStdString(&git.RunOpts{Dir: dst})
			return sha, stderr, err
		}

		for _, refused := range []struct{ file, message, want string }{
			{"a.txt", "no ticket", "message does not match"},
			{"secret/a.txt", "ABC-1 a", "branch main is protected from changing file secret/a.txt"},
		} {
			_, stderr, err := push(refused.file, refused.message)
			require.Error(t, err)
			assert.Contains(t, stderr, refused.want)
			assert.Equal(t, []string{"ask", "facts"}, takeCalls())
			assert.Equal(t, start, head())
		}

		killAtFacts.Store(true)
		_, _, err = push("b.txt", "ABC-2 b")
		require.Error(t, err)
		assert.Equal(t, []string{"ask", "facts"}, takeCalls())
		assert.Equal(t, start, head(), "nothing of the push is left on the branch")

		// the pod is back: the same push goes through, no lock was left behind
		killAtFacts.Store(false)
		sha, stderr, err := push("b.txt", "ABC-2 b")
		require.NoError(t, err, stderr)
		assert.Equal(t, []string{"ask", "facts"}, takeCalls())
		assert.Equal(t, sha, head())
	})
}
