// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpod

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpValid(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, op := range []Op{
		{Name: OpArchive, Commit: sha, Format: "zip"},
		{Name: OpArchive, Commit: sha, Format: "tar.gz", Prefix: true},
		{Name: OpBundle, Commit: sha},
		{Name: OpRawDiff, Commit: "abcd", Type: "diff"},
		{Name: OpRawDiff, Commit: sha, Type: "patch"},
		{Name: OpPullDiff, Base: sha, Pull: 3, Type: "binary"},
		{Name: OpFile, Commit: sha, Path: "a/b c.txt"},
		{Name: OpFile, Commit: sha, Path: "a/b c.txt", Detail: true}, // for a preview
		{Name: OpFile, Commit: sha, Path: "--output=x"},              // a file can be called that: it is never an argument of its own
		{Name: OpFile, Commit: sha, Path: ":(glob)**&op=blob\xff"},
		{Name: OpBlob, Commit: sha},
		{Name: OpView, Commit: sha},
		{Name: OpView, Commit: sha, Path: "docs/--output=x", Lang: "pt-BR", Full: true},
		{Name: OpView, Commit: sha, Path: "docs", Full: true, Detail: true},
		{Name: OpView, Commit: sha, Lang: "en-US", Light: true},
		{Name: OpView, Commit: sha, Lang: "en-US", Count: true},
		{Name: OpView, Commit: sha, Full: true, Count: true},
		{Name: OpBlob, Commit: sha, Detail: true},
		{Name: OpTree, Commit: sha, Limit: 1},
		{Name: OpTree, Commit: sha, Full: true, Skip: 2000, Limit: 1000},
		{Name: OpTree, Commit: sha, Path: "a/--output=x", Files: true, Limit: 1},
		{Name: OpTree, Commit: sha, Path: "a", Sorted: true, Skip: 1 << 40, Limit: 1},
		{Name: OpPaths, Commit: sha, Paths: []string{"a", ""}},
		{Name: OpObjects, Paths: []string{"abcdef0"}},
		{Name: OpObjects, Paths: []string{sha, "0123456789abcdef", sha}},
		{Name: OpLockables, Commit: sha, Paths: []string{"a"}},
		{Name: OpLockables, Commit: sha, Paths: []string{"a/b.bin", "--output=x", "a&paths=b"}},
		{Name: OpPaths, Commit: sha, Paths: []string{".github/FUNDING.yml", "--output=x", "", "a&paths=b", ""}, Exts: []string{".md", ".yaml"}, Fold: 1, Skip: 3, Limit: 8 << 20},
		PathsOp(sha, git.PathQuery{Groups: [][]string{{"a", "b"}, {"c"}}, Exts: []string{".md"}, Limit: 5}, 0),
		BlameOp(sha, "a/--output=x", git.BlameOptions{MaxSize: 8 << 20}),
		BlameOp(sha, "a", git.BlameOptions{NoIgnoreRevs: true, MaxSize: 1, From: 3, To: 1002}),
		BlameOp(sha, "a", git.BlameOptions{NoIgnoreRevs: true, MaxSize: 1, From: 1}), // only what the path is
		CommitsOp(git.CommitListOptions{Commit: sha, Limit: 50}),
		CommitsOp(git.CommitListOptions{Commit: sha, Skip: 1 << 30, Limit: 1000, Count: true, History: true, Links: true}),
		CommitsOp(git.CommitListOptions{Commit: sha, Not: sha, Path: "a/--output=x", Limit: 1, Count: true, Renames: true, Stat: true, Files: true}),
		CommitsOp(git.CommitListOptions{Commit: sha, Path: "a", Follow: true, Skip: 3, Limit: 2, Stat: true, Files: true}),
		CommitsOp(git.CommitListOptions{Commit: sha, Query: "--all author:x & op=blob \xff", All: true, History: true, Links: true}),
	} {
		assert.True(t, op.Valid(), "%+v", op)
		got, err := decodeOp(op.encode())
		require.NoError(t, err)
		assert.Equal(t, op, got)
	}
	for _, op := range []Op{
		{},
		{Name: "run", Commit: sha},
		{Name: OpArchive, Commit: "--output=/tmp/x", Format: "zip"},
		{Name: OpArchive, Commit: "main", Format: "zip"},
		{Name: OpArchive, Commit: "ABCD", Format: "zip"},
		{Name: OpArchive, Commit: sha, Format: "tar"},
		{Name: OpArchive, Commit: sha, Format: "zip", Type: "diff"},
		{Name: OpBundle, Commit: sha, Prefix: true},
		{Name: OpRawDiff, Commit: "abc", Type: "diff"},
		{Name: OpRawDiff, Commit: sha, Type: "stat"},
		{Name: OpPullDiff, Base: sha, Type: "diff"},
		{Name: OpPullDiff, Base: sha, Pull: -1, Type: "diff"},
		{Name: OpPullDiff, Base: sha, Pull: 1, Type: "diff", Commit: sha},
		{Name: OpFile, Commit: sha},
		{Name: OpFile, Commit: "main", Path: "a"},
		{Name: OpFile, Commit: sha, Path: "/etc/passwd"},
		{Name: OpFile, Commit: sha, Path: "../a"},
		{Name: OpFile, Commit: sha, Path: "a/../../b"},
		{Name: OpFile, Commit: sha, Path: "a//b"},
		{Name: OpFile, Commit: sha, Path: "a/"},
		{Name: OpFile, Commit: sha, Path: "a\x00b"},
		{Name: OpFile, Commit: sha, Path: strings.Repeat("a", 4097)},
		{Name: OpBlob, Commit: sha, Path: "a"},
		{Name: OpBlob, Commit: sha, Full: true},
		{Name: OpFile, Commit: sha, Path: "a", Lang: "en"},
		{Name: OpView, Commit: "main"},
		{Name: OpView, Commit: sha, Light: true, Full: true},
		{Name: OpView, Commit: sha, Light: true, Detail: true},
		{Name: OpFile, Commit: sha, Path: "a", Light: true},
		{Name: OpView, Commit: sha, Path: "a", Count: true},
		{Name: OpView, Commit: sha, Light: true, Count: true},
		{Name: OpView, Commit: sha, Detail: true, Count: true},
		{Name: OpFile, Commit: sha, Path: "a", Count: true},
		{Name: OpTree, Commit: sha, Count: true},
		{Name: OpView, Commit: sha, Path: "a/../b"},
		{Name: OpView, Commit: sha, Path: "/"},
		{Name: OpView, Commit: sha, Lang: "en US"},
		{Name: OpView, Commit: sha, Lang: "--all"},
		{Name: OpView, Commit: sha, Lang: "en/../x"},
		{Name: OpView, Commit: sha, Format: "zip"},
		{Name: OpArchive, Commit: sha, Format: "zip", Path: "a"},
		{Name: OpBundle, Commit: sha, Detail: true},
		{Name: OpTree, Commit: sha},
		{Name: OpTree, Commit: "main", Limit: 1},
		{Name: OpTree, Commit: sha, Limit: -1},
		{Name: OpTree, Commit: sha, Limit: maxTreeEntries + 1},
		{Name: OpTree, Commit: sha, Skip: -1, Limit: 1},
		{Name: OpTree, Commit: sha, Limit: 1, Path: "a/../b"},
		{Name: OpTree, Commit: sha, Limit: 1, Path: "--output=x/.."},
		{Name: OpTree, Commit: sha, Full: true, Files: true, Limit: 1},
		{Name: OpTree, Commit: sha, Full: true, Sorted: true, Limit: 1},
		{Name: OpTree, Commit: sha, Files: true, Sorted: true, Limit: 1},
		{Name: OpView, Commit: sha, Sorted: true},
		{Name: OpView, Commit: sha, Files: true},
		{Name: OpBlob, Commit: sha, Files: true},
		{Name: OpTree, Commit: sha, Limit: 1, Detail: true},
		{Name: OpView, Commit: sha, Limit: 1},
		{Name: OpBlob, Commit: sha, Skip: 1},
		{Name: OpPaths, Commit: sha},
		{Name: OpObjects},
		{Name: OpObjects, Paths: []string{"abcdef"}},      // too short to be an ID
		{Name: OpObjects, Paths: []string{"ABCDEF0"}},     // no ID
		{Name: OpObjects, Paths: []string{"main"}},        // a ref
		{Name: OpObjects, Paths: []string{"--all"}},       // an option
		{Name: OpObjects, Paths: []string{"abcdef0", ""}}, // an empty one
		{Name: OpObjects, Paths: make([]string, MaxObjects+1)},
		{Name: OpObjects, Commit: sha, Paths: []string{"abcdef0"}},
		{Name: OpObjects, Path: "a", Paths: []string{"abcdef0"}},
		{Name: OpObjects, Paths: []string{"abcdef0"}, Limit: 1},
		{Name: OpLockables, Commit: sha},
		{Name: OpLockables, Paths: []string{"a"}},
		{Name: OpLockables, Commit: "main", Paths: []string{"a"}},
		{Name: OpLockables, Commit: sha, Paths: []string{"../a"}},
		{Name: OpLockables, Commit: sha, Paths: []string{"a", ""}},
		{Name: OpLockables, Commit: sha, Paths: make([]string, maxPaths+1)},
		{Name: OpLockables, Commit: sha, Path: "a", Paths: []string{"a"}},
		{Name: OpLockables, Commit: sha, Paths: []string{"a"}, Full: true},
		{Name: OpBlob, Commit: sha, Paths: []string{"a"}},
		{Name: OpPaths, Commit: sha, Paths: []string{"a"}},         // a group without its end
		{Name: OpPaths, Commit: sha, Paths: []string{"", "a", ""}}, // a group without a path
		{Name: OpPaths, Commit: sha, Paths: []string{"a", "", ""}}, // the same
		{Name: OpPaths, Commit: sha, Paths: []string{"../a", ""}},  // no path of a tree
		{Name: OpPaths, Commit: sha, Paths: []string{"a/", ""}},    // the same
		{Name: OpPaths, Commit: "main", Paths: []string{"a", ""}},  // no commit ID
		{Name: OpPaths, Commit: sha, Paths: []string{"a", ""}, Exts: []string{"md"}},
		{Name: OpPaths, Commit: sha, Paths: []string{"a", ""}, Exts: []string{".*"}},
		{Name: OpPaths, Commit: sha, Paths: []string{"a", ""}, Limit: -1},
		{Name: OpPaths, Commit: sha, Paths: []string{"a", ""}, Path: "a"},
		{Name: OpPaths, Commit: sha, Paths: append(slices.Repeat([]string{"a"}, maxPaths), "")},
		PathsOp("", git.PathQuery{Groups: [][]string{{"a"}}}, 0), // the head of a branch: the main instance looks it up
		PathsOp(sha, git.PathQuery{Groups: [][]string{{"a"}, {}}}, 0),
		{Name: OpView, Commit: sha, Paths: []string{"a", ""}},
		{Name: OpTree, Commit: sha, Limit: 1, Exts: []string{".md"}},
		{Name: OpFile, Commit: sha, Path: "a", Fold: 1},
		{Name: OpPaths, Commit: sha, Paths: []string{"a", ""}, Fold: -1},
		{Name: OpPaths, Commit: sha, Paths: []string{"a", ""}, Fold: 3},
		BlameOp(sha, "a", git.BlameOptions{}),                            // no size limit
		BlameOp(sha, "a", git.BlameOptions{MaxSize: -1}),                 // the same
		BlameOp(sha, "", git.BlameOptions{MaxSize: 1}),                   // no path
		BlameOp(sha, "../a", git.BlameOptions{MaxSize: 1}),               // no path of a tree
		BlameOp("main", "a", git.BlameOptions{MaxSize: 1}),               // no commit ID
		BlameOp("-L1,2", "a", git.BlameOptions{MaxSize: 1}),              // the same
		BlameOp(sha, "a", git.BlameOptions{MaxSize: 1, From: -1}),        // no line
		BlameOp(sha, "a", git.BlameOptions{MaxSize: 1, From: 1, To: -1}), // the same
		BlameOp(sha, "a", git.BlameOptions{MaxSize: 1, To: 5}),           // an end without a start
		{Name: OpBlame, Commit: sha, Path: "a", MaxSize: 1, Full: true},  // no argument of another operation
		{Name: OpBlame, Commit: sha, Path: "a", MaxSize: 1, Lang: "en"},  // the same
		{Name: OpBlame, Commit: sha, Path: "a", MaxSize: 1, Limit: 1},    // the same
		{Name: OpBlame, Commit: sha, Path: "a", MaxSize: 1, Paths: []string{"a", ""}},
		CommitsOp(git.CommitListOptions{Commit: sha}),                                                 // no page size
		CommitsOp(git.CommitListOptions{Commit: sha, Limit: maxListedCommits + 1}),                    // too many
		CommitsOp(git.CommitListOptions{Commit: sha, Skip: -1, Limit: 1}),                             // no page
		CommitsOp(git.CommitListOptions{Commit: "main", Limit: 1}),                                    // no commit ID
		CommitsOp(git.CommitListOptions{Commit: "--all", Limit: 1}),                                   // the same
		CommitsOp(git.CommitListOptions{Commit: sha, Not: "main", Limit: 1}),                          // the same
		CommitsOp(git.CommitListOptions{Commit: sha, Not: "--all", Limit: 1}),                         // the same
		CommitsOp(git.CommitListOptions{Commit: sha, Path: "../a", Limit: 1}),                         // no path of a tree
		CommitsOp(git.CommitListOptions{Commit: sha, Path: "a/", Limit: 1}),                           // the same
		CommitsOp(git.CommitListOptions{Commit: sha, Path: ":(glob)**", Limit: 1}),                    // a pattern
		CommitsOp(git.CommitListOptions{Commit: sha, Follow: true, Limit: 1}),                         // no file to follow
		CommitsOp(git.CommitListOptions{Commit: sha, Renames: true, Limit: 1}),                        // no file that was renamed
		CommitsOp(git.CommitListOptions{Commit: sha, Path: "a", Follow: true, Not: sha, Limit: 1}),    // not what following takes
		CommitsOp(git.CommitListOptions{Commit: sha, Path: "a", Follow: true, Count: true, Limit: 1}), // the same
		CommitsOp(git.CommitListOptions{Commit: sha, All: true, Limit: 1}),                            // only a search looks at all branches
		CommitsOp(git.CommitListOptions{Commit: sha, Query: "a", Limit: 1}),                           // a search has no pages
		CommitsOp(git.CommitListOptions{Commit: sha, Query: "a", Path: "a"}),                          // and no path
		CommitsOp(git.CommitListOptions{Commit: sha, Query: "a\x00b"}),                                // no text
		CommitsOp(git.CommitListOptions{Commit: sha, Query: strings.Repeat("a", maxCommitQuery+1)}),   // too long
		{Name: OpCommits, Commit: sha, Limit: 1, Full: true},                                          // no argument of another operation
		{Name: OpCommits, Commit: sha, Limit: 1, Paths: []string{"a"}},                                // the same
		{Name: OpCommits, Commit: sha, Limit: 1, Lang: "en"},                                          // the same
		{Name: OpView, Commit: sha, History: true},                                                    // no argument of a commit list elsewhere
		{Name: OpView, Commit: sha, Query: "a"},
		{Name: OpTree, Commit: sha, Limit: 1, Follow: true},
		{Name: OpBlob, Commit: sha, Links: true},
		{Name: OpFile, Commit: sha, Path: "a", Stat: true},
		{Name: OpFile, Commit: sha, Path: "a", Renames: true},
		{Name: OpBlob, Commit: sha, All: true},
		{Name: OpFile, Commit: sha, Path: "a", NoIgnoreRevs: true}, // no argument of blame elsewhere
		{Name: OpView, Commit: sha, MaxSize: 1},
		{Name: OpTree, Commit: sha, Limit: 1, From: 1, To: 2},
	} {
		assert.False(t, op.Valid(), "%+v", op)
		_, err := decodeOp(op.encode())
		require.Error(t, err, "%+v", op)
	}
	for _, encoded := range []string{"op=bundle&commit=aaaa&commit=bbbb", "op=bundle&commit=aaaa&extra=1", "op=bundle&commit=aaaa", "op=pull-diff&base=aaaa&pull=01&type=diff", "op=tree&commit=aaaa&limit=01", "op=tree&commit=aaaa&limit=1&skip=x", "commit=aaaa&op=paths&paths=a&paths=&paths=", "commit=aaaa&op=paths&paths=a", "commit=aaaa&fold=1&fold=1&op=paths&paths=a&paths=", "commit=aaaa&fold=01&op=paths&paths=a&paths=", "commit=aaaa&maxsize=1&op=blame&path=a&to=01&from=1", "commit=aaaa&maxsize=x&op=blame&path=a", "commit=aaaa&maxsize=1&noignorerevs=true&op=blame&path=a"} {
		_, err := decodeOp(encoded)
		require.Error(t, err, encoded)
	}
}

func TestOpToken(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	now := time.Unix(1_800_000_000, 0)
	op := Op{Name: OpBundle, Commit: strings.Repeat("a", 40)}
	token, err := NewOpToken("p-1", "10.git", op, now)
	require.NoError(t, err)
	_, _, err = verifyOpToken(token, "p-1", "10.git", op.encode(), op, now)
	require.NoError(t, err)

	other := Op{Name: OpBundle, Commit: strings.Repeat("b", 40)}
	for name, check := range map[string]func() error{
		"another share":  func() error { _, _, err := verifyOpToken(token, "p-2", "10.git", op.encode(), op, now); return err },
		"another folder": func() error { _, _, err := verifyOpToken(token, "p-1", "11.git", op.encode(), op, now); return err },
		"another argument": func() error {
			_, _, err := verifyOpToken(token, "p-1", "10.git", other.encode(), other, now)
			return err
		},
		"expired": func() error {
			_, _, err := verifyOpToken(token, "p-1", "10.git", op.encode(), op, now.Add(time.Hour))
			return err
		},
		"used for git": func() error { return verify(token, "p-1", "10.git", OpBundle, op.encode(), now) },
	} {
		require.Error(t, check(), name)
	}
	gitToken, err := NewToken("p-1", "10.git", OpBundle, op.encode(), now)
	require.NoError(t, err)
	_, _, err = verifyOpToken(gitToken, "p-1", "10.git", op.encode(), op, now)
	require.Error(t, err, "a git token is no operation token")
}

// newOpRepo makes a repository with two commits in folder 10.git of share p-1 under a shares root.
func newOpRepo(t *testing.T) (dir, first, second string) {
	root := t.TempDir()
	t.Cleanup(test.MockVariableValue(&setting.RepoStorage.SharesRoot, root))
	dir = filepath.Join(root, "p-1", "10.git")
	work := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command("git", args...)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a",
			"GIT_COMMITTER_EMAIL=a@example.com", "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\n"), 0o644))
	run("add", ".")
	run("commit", "-m", "first")
	first = run("rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(work, "a.txt"), []byte("two\n"), 0o644))
	run("commit", "-am", "second")
	second = run("rev-parse", "HEAD")
	run("update-ref", "refs/pull/1/head", second)
	run("clone", "--bare", "--mirror", work, dir)
	return dir, first, second
}

// Every operation gives the same bytes through a pod as the same function of modules/git run directly, and the pod
// takes a token only once.
func TestOpenSameOutput(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	dir, first, second := newOpRepo(t)
	calls := 0
	handler := Handler("p-1", nil)
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; handler.ServeHTTP(w, r) }))
	defer pod.Close()
	defer test.MockVariableValue(&Address, func(string) string { return pod.URL })()

	gitRepo, err := git.OpenRepository(t.Context(), dir)
	require.NoError(t, err)
	defer gitRepo.Close()
	for _, op := range []Op{
		{Name: OpArchive, Commit: second, Format: "zip"},
		{Name: OpArchive, Commit: second, Format: "tar.gz", Prefix: true},
		{Name: OpBundle, Commit: second},
		{Name: OpRawDiff, Commit: second, Type: "diff"},
		{Name: OpRawDiff, Commit: first[:7], Type: "patch"},
		{Name: OpPullDiff, Base: first, Pull: 1, Type: "patch"},
		{Name: OpPullDiff, Base: first, Pull: 1, Type: "binary"},
		{Name: OpFile, Commit: second, Path: "a.txt"},
		{Name: OpBlob, Commit: "5626abf0f72e58d7a153368ba57db4c673c0e171"},
		{Name: OpView, Commit: second, Full: true},
		{Name: OpView, Commit: first, Lang: "en-US"},
		{Name: OpView, Commit: second, Path: "a.txt"},
		{Name: OpView, Commit: second, Full: true, Detail: true},
		{Name: OpTree, Commit: second, Path: "a.txt", Limit: 1},
		{Name: OpTree, Commit: second, Files: true, Skip: 1, Limit: 10},
		{Name: OpTree, Commit: second, Sorted: true, Limit: 10},
		PathsOp(second, git.PathQuery{Groups: [][]string{{"none", "a.txt"}, {"A.TXT"}, {"A.TXT"}}, Fold: 2, Limit: 100}, 0),
		{Name: OpView, Commit: second, Path: "a.txt", Detail: true},
		{Name: OpBlob, Commit: "5626abf0f72e58d7a153368ba57db4c673c0e171", Detail: true},
		{Name: OpTree, Commit: second, Limit: 10},
		{Name: OpTree, Commit: second, Full: true, Skip: 1, Limit: 1},
		BlameOp(second, "a.txt", git.BlameOptions{MaxSize: 1 << 20}),
		BlameOp(second, "a.txt", git.BlameOptions{NoIgnoreRevs: true, MaxSize: 1 << 20, From: 1, To: 1000}),
	} {
		var want bytes.Buffer
		require.NoError(t, runOp(t.Context(), gitRepo, op, &want))
		require.NotZero(t, want.Len(), op.Name)
		rc, err := Open(t.Context(), "p-1", "10.git", op)
		require.NoError(t, err, "%+v", op)
		got, err := io.ReadAll(rc)
		rc.Close()
		require.NoError(t, err)
		assert.Equal(t, want.Bytes(), got, "%+v", op)
		if op.Name == OpBundle { // streamed to stdout, still a whole bundle
			file := filepath.Join(t.TempDir(), "b.bundle")
			require.NoError(t, os.WriteFile(file, got, 0o644))
			out, err := exec.Command("git", "bundle", "list-heads", file).CombinedOutput()
			require.NoError(t, err, string(out))
			assert.Contains(t, string(out), second)
		}
	}

	t.Run("unknown commit", func(t *testing.T) {
		_, err := Open(t.Context(), "p-1", "10.git", Op{Name: OpRawDiff, Commit: strings.Repeat("f", 40), Type: "diff"})
		assert.True(t, git.IsErrNotExist(err), "%v", err)
		_, err = Open(t.Context(), "p-1", "10.git", Op{Name: OpFile, Commit: second, Path: "none.txt"})
		assert.True(t, git.IsErrNotExist(err), "%v", err)
		_, err = Open(t.Context(), "p-1", "10.git", Op{Name: OpView, Commit: second, Path: "none"})
		assert.True(t, git.IsErrNotExist(err), "%v", err)
		_, err = Open(t.Context(), "p-1", "11.git", Op{Name: OpBundle, Commit: second})
		require.ErrorIs(t, err, ErrUnavailable, "a repository the pod lacks runs in the main instance")
		assert.False(t, git.IsErrNotExist(err))
	})
	t.Run("invalid operation makes no call", func(t *testing.T) {
		before := calls
		_, err := Open(t.Context(), "p-1", "10.git", Op{Name: OpRawDiff, Commit: "-p", Type: "diff"})
		require.Error(t, err)
		assert.Equal(t, before, calls)
	})
	t.Run("replay and forged header", func(t *testing.T) {
		op := Op{Name: OpBundle, Commit: second}
		token, err := NewOpToken("p-1", "10.git", op, time.Now())
		require.NoError(t, err)
		post := func(encoded string) int {
			req, err := http.NewRequest(http.MethodPost, pod.URL+"/op?"+url.Values{"folder": {"10.git"}}.Encode(), nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set(opHeader, encoded)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return resp.StatusCode
		}
		assert.Equal(t, http.StatusUnauthorized, post(Op{Name: OpBundle, Commit: first}.encode()), "another commit")
		assert.Equal(t, http.StatusBadRequest, post("op=run&cmd=gc"))
		assert.Equal(t, http.StatusOK, post(op.encode()))
		assert.Equal(t, http.StatusUnauthorized, post(op.encode()), "used before")
	})
	t.Run("pod down", func(t *testing.T) {
		defer test.MockVariableValue(&Address, func(string) string { return "http://127.0.0.1:1" })()
		_, err := Open(t.Context(), "p-1", "10.git", Op{Name: OpBundle, Commit: second})
		require.ErrorIs(t, err, ErrUnavailable)
	})
}

// A failure after the output started is the reader's error, never a short output taken for a whole one.
func TestOpenTruncated(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", errorTrailer)
		_, _ = w.Write([]byte("partial"))
		w.Header().Set(errorTrailer, "git failed")
	}))
	defer pod.Close()
	defer test.MockVariableValue(&Address, func(string) string { return pod.URL })()
	rc, err := Open(t.Context(), "p-1", "10.git", Op{Name: OpBundle, Commit: strings.Repeat("a", 40)})
	require.NoError(t, err)
	defer rc.Close()
	got, err := io.ReadAll(rc)
	require.ErrorContains(t, err, "git failed")
	assert.Equal(t, "partial", string(got))

	t.Run("a blame", func(t *testing.T) {
		dir, _, second := newOpRepo(t)
		gitRepo, err := git.OpenRepository(t.Context(), dir)
		require.NoError(t, err)
		defer gitRepo.Close()
		op := BlameOp(second, "a.txt", git.BlameOptions{MaxSize: 1 << 20})
		var whole bytes.Buffer
		require.NoError(t, runOp(t.Context(), gitRepo, op, &whole))
		for _, cut := range []int{0, 1, whole.Len() / 2, whole.Len() - 1, whole.Len()} {
			pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Trailer", errorTrailer)
				_, _ = w.Write(whole.Bytes()[:cut])
				w.Header().Set(errorTrailer, "git failed")
			}))
			restore := test.MockVariableValue(&Address, func(string) string { return pod.URL })
			rc, err := Open(t.Context(), "p-1", "10.git", op)
			require.NoError(t, err)
			_, err = git.ReadBlame(gitRepo, rc)
			rc.Close()
			require.Error(t, err, "cut after %d of %d bytes", cut, whole.Len())
			restore()
			pod.Close()
		}
	})
}

// Before any output, only a 404 is the operation's own answer (a missing commit); a refused token, a busy pod and a
// failure are the pod's trouble, so the main instance runs the operation itself.
func TestOpenFallbackStatuses(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	status := 0
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "x", status) }))
	defer pod.Close()
	defer test.MockVariableValue(&Address, func(string) string { return pod.URL })()
	op := Op{Name: OpBundle, Commit: strings.Repeat("a", 40)}
	for _, status = range []int{
		http.StatusBadRequest, // an operation the pod doesn't know: a pod of an older version
		http.StatusUnauthorized, http.StatusMisdirectedRequest, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable,
	} {
		_, err := Open(t.Context(), "p-1", "10.git", op)
		require.ErrorIs(t, err, ErrUnavailable, "%d", status)
	}
	status = http.StatusNotFound
	_, err := Open(t.Context(), "p-1", "10.git", op)
	assert.True(t, git.IsErrNotExist(err), "%v", err)
	status = http.StatusForbidden
	_, err = Open(t.Context(), "p-1", "10.git", op)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrUnavailable)
}

// A pod runs at most MAX_OPERATIONS operations at once and answers any more 503 without using their tokens.
func TestServeOpBusy(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	_, _, second := newOpRepo(t)
	slots := newOpSlots(1)
	used := &usedTokens{ids: map[string]time.Time{}}
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { serveOp(w, r, "p-1", used, slots) }))
	defer pod.Close()
	defer test.MockVariableValue(&Address, func(string) string { return pod.URL })()
	op := Op{Name: OpRawDiff, Commit: second, Type: "diff"}

	slots.heavy <- struct{}{} // one operation running
	_, err := Open(t.Context(), "p-1", "10.git", op)
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Empty(t, used.ids, "a busy pod takes no token")
	file, err := Open(t.Context(), "p-1", "10.git", Op{Name: OpFile, Commit: second, Path: "a.txt"})
	require.NoError(t, err, "file reads have slots of their own")
	_, err = io.ReadAll(file)
	file.Close()
	require.NoError(t, err)
	file, err = Open(t.Context(), "p-1", "10.git", PathsOp(second, git.PathQuery{Groups: [][]string{{"a.txt"}}}, 0))
	require.NoError(t, err, "and so has a read of some paths")
	file.Close()
	_, err = Open(t.Context(), "p-1", "10.git", Op{Name: OpView, Commit: second, Full: true})
	require.ErrorIs(t, err, ErrUnavailable, "a view that walks the whole history is no light read")
	clear(used.ids)
	<-slots.heavy
	rc, err := Open(t.Context(), "p-1", "10.git", op)
	require.NoError(t, err)
	_, err = io.ReadAll(rc)
	rc.Close()
	require.NoError(t, err)
	assert.Empty(t, slots.heavy, "the slot is free again")
}

// A caller that goes away mid-stream gets an error, and the pod's request is cancelled with it.
func TestOpenClientGone(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	cancelled := make(chan struct{})
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(cancelled)
	}))
	defer pod.Close()
	defer test.MockVariableValue(&Address, func(string) string { return pod.URL })()
	ctx, cancel := context.WithCancel(t.Context())
	rc, err := Open(ctx, "p-1", "10.git", Op{Name: OpBundle, Commit: strings.Repeat("a", 40)})
	require.NoError(t, err)
	defer rc.Close()
	buf := make([]byte, 7)
	_, err = io.ReadFull(rc, buf)
	require.NoError(t, err)
	cancel()
	_, err = io.ReadAll(rc)
	require.Error(t, err)
	select {
	case <-cancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("the pod's request wasn't cancelled")
	}
}

func TestOpenNoAnswer(t *testing.T) {
	defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32))()
	defer test.MockVariableValue(&opAnswerTimeout, 100*time.Millisecond)()
	defer noAnswer.Clear()
	release := make(chan struct{})
	pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select { // takes the request and never answers
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer pod.Close()
	defer close(release)
	defer test.MockVariableValue(&Address, func(string) string { return pod.URL })()
	sha := strings.Repeat("a", 40)

	// a light operation gives up, so that the main instance reads here
	start := time.Now()
	_, err := Open(t.Context(), "p-1", "1.git", Op{Name: OpFile, Commit: sha, Path: "a", Detail: true})
	require.ErrorIs(t, err, ErrUnavailable)
	assert.Less(t, time.Since(start), 5*time.Second)

	// for a while the next light operations don't ask the pod at all, so a text with many previews waits once
	start = time.Now()
	for range 20 {
		_, err = Open(t.Context(), "p-1", "1.git", Op{Name: OpBlob, Commit: sha})
		require.ErrorIs(t, err, ErrUnavailable)
	}
	assert.Less(t, time.Since(start), 90*time.Millisecond)
	_, err = Open(t.Context(), "p-2", "1.git", Op{Name: OpBlob, Commit: sha}) // another share is asked
	require.ErrorIs(t, err, ErrUnavailable)
	assert.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)
	// and then the pod is asked again
	defer test.MockVariableValue(&noAnswerPause, time.Duration(0))()
	noAnswer.Clear()
	start = time.Now()
	_, err = Open(t.Context(), "p-1", "1.git", Op{Name: OpBlob, Commit: sha})
	require.ErrorIs(t, err, ErrUnavailable)
	assert.GreaterOrEqual(t, time.Since(start), 100*time.Millisecond)
	_, err = Open(t.Context(), "p-1", "1.git", Op{Name: OpBlob, Commit: sha}) // a pause of 0 has ended
	require.ErrorIs(t, err, ErrUnavailable)
	assert.GreaterOrEqual(t, time.Since(start), 200*time.Millisecond)

	// an archive may take its time: only the caller ends the wait
	ctx, cancel := context.WithTimeout(t.Context(), 400*time.Millisecond)
	defer cancel()
	_, err = Open(ctx, "p-1", "1.git", Op{Name: OpArchive, Commit: sha, Format: "zip"})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}
