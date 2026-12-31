// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	audit_model "forgejo.org/models/audit"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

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
			return private.HookPreReceiveWithFacts(t.Context(), 1, opts(from, to, branch), work)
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
