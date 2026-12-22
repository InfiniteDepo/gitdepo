// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

//go:build unix

package packcache

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With PACKCACHE_TEST_HOOK set, the test binary is the pack-objects hook, as `gitdepo-hook hook pack-objects` is.
func TestMain(m *testing.M) {
	if os.Getenv("PACKCACHE_TEST_HOOK") != "" {
		var opts Options
		flags := flag.NewFlagSet("hook", flag.ExitOnError)
		flags.StringVar(&opts.Dir, "dir", "", "")
		flags.Int64Var(&opts.MaxSize, "max-size", 0, "")
		flags.StringVar(&opts.Git, "git", "git", "")
		_ = flags.Parse(os.Args[1:])
		repoID, _ := strconv.ParseInt(os.Getenv("PACKCACHE_TEST_REPO_ID"), 10, 64)
		wd, _ := os.Getwd()
		if err := Serve(context.Background(), opts, repoID, wd, flags.Args(), os.Stdin, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// newRepo makes a bare repository with a few commits and returns its path.
func newRepo(t *testing.T) string {
	dir := t.TempDir()
	work := filepath.Join(dir, "work")
	gitRun(t, dir, "init", "-q", "-b", "main", work)
	for i := range 5 {
		require.NoError(t, os.WriteFile(filepath.Join(work, "f"), bytes.Repeat([]byte(strconv.Itoa(i)), 50000), 0o644))
		gitRun(t, work, "add", ".")
		gitRun(t, work, "commit", "-q", "-m", strconv.Itoa(i))
	}
	bare := filepath.Join(dir, "repo.git")
	gitRun(t, dir, "clone", "-q", "--bare", work, bare)
	return bare
}

func commit(t *testing.T, bare, msg string) {
	work := filepath.Join(t.TempDir(), "w")
	gitRun(t, filepath.Dir(work), "clone", "-q", bare, work)
	gitRun(t, work, "commit", "-q", "--allow-empty", "-m", msg)
	gitRun(t, work, "push", "-q", "origin", "HEAD:main")
}

var packArgs = []string{"git", "pack-objects", "--revs", "--thin", "--stdout", "--delta-base-offset"}

func serve(t *testing.T, opts Options, repo, input string) ([]byte, error) {
	var out, stderr bytes.Buffer
	err := Serve(t.Context(), opts, 1, repo, packArgs, strings.NewReader(input), &out, &stderr)
	return out.Bytes(), err
}

func testOptions(t *testing.T) Options {
	return Options{Dir: t.TempDir(), Git: "git"}
}

// slowGit is a git that waits before running pack-objects, so that requests overlap.
func slowGit(t *testing.T, wait string) string {
	path := filepath.Join(t.TempDir(), "git")
	script := "#!/bin/sh\nfor a; do [ \"$a\" = pack-objects ] && sleep " + wait + "; done\nexec git \"$@\"\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0o755))
	return path
}

func packFiles(t *testing.T, dir string) []string {
	matches, err := filepath.Glob(filepath.Join(dir, "*", "*"+packExt))
	require.NoError(t, err)
	return matches
}

func TestHitIsByteIdentical(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	head := gitRun(t, repo, "rev-parse", "main")

	first, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(first, []byte("PACK")))
	second, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assert.Equal(t, first, second)

	s := GetStats(opts.Dir)
	assert.EqualValues(t, 1, s.Misses)
	assert.EqualValues(t, 1, s.Hits)
	assert.Equal(t, 1, s.Entries)
	assert.EqualValues(t, len(first), s.Bytes)

	// a different request is a different entry
	_, err = serve(t, opts, repo, head+"\n--not\n"+gitRun(t, repo, "rev-parse", "main~2")+"\n")
	require.NoError(t, err)
	assert.EqualValues(t, 2, GetStats(opts.Dir).Misses)
}

func TestPushInvalidates(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	head := gitRun(t, repo, "rev-parse", "main")
	_, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)

	// the same request after a push: the ref state changed, so the old entry is never served
	commit(t, repo, "pushed")
	_, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	s := GetStats(opts.Dir)
	assert.EqualValues(t, 2, s.Misses)
	assert.Zero(t, s.Hits)

	// so does a ref update that adds no objects (a tag: --include-tag answers change)
	gitRun(t, repo, "tag", "v1", head)
	_, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assert.EqualValues(t, 3, GetStats(opts.Dir).Misses)

	// and a repack (another pack set)
	gitRun(t, repo, "repack", "-a", "-d", "-q")
	_, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assert.EqualValues(t, 4, GetStats(opts.Dir).Misses)
	assert.Zero(t, GetStats(opts.Dir).Hits)
}

func TestConcurrentRequestsShareOneBuild(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	opts.Git = slowGit(t, "0.5")
	head := gitRun(t, repo, "rev-parse", "main")

	const n = 8
	outs := make([][]byte, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { outs[i], errs[i] = serve(t, opts, repo, head+"\n") })
	}
	wg.Wait()
	for i := range n {
		require.NoError(t, errs[i])
		assert.Equal(t, outs[0], outs[i])
	}
	require.True(t, bytes.HasPrefix(outs[0], []byte("PACK")))
	s := GetStats(opts.Dir)
	assert.EqualValues(t, 1, s.Misses, "one build")
	assert.EqualValues(t, n-1, s.Hits)
	assert.Equal(t, 1, s.Entries)
}

// A real clone through git upload-pack with the hook, as gitdepo runs it.
func TestCloneThroughHook(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	exe, err := os.Executable()
	require.NoError(t, err)
	// the local transport drops GIT_CONFIG_* from upload-pack's environment: set them as gitdepo does, for upload-pack
	uploadPack := filepath.Join(t.TempDir(), "upload-pack")
	require.NoError(t, os.WriteFile(uploadPack, []byte("#!/bin/sh\nGIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=uploadpack.packObjectsHook "+
		"GIT_CONFIG_VALUE_0='"+exe+" --dir="+opts.Dir+" --git=git --' exec git upload-pack \"$@\"\n"), 0o755))
	clone := func(dst string) {
		cmd := exec.Command("git", "clone", "-q", "--no-local", "--bare", "--upload-pack="+uploadPack, repo, dst)
		cmd.Env = append(os.Environ(), "PACKCACHE_TEST_HOOK=1", "PACKCACHE_TEST_REPO_ID=7")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		gitRun(t, dst, "fsck", "--no-progress")
	}
	dir := t.TempDir()
	clone(filepath.Join(dir, "a.git"))
	clone(filepath.Join(dir, "b.git"))
	s := GetStats(opts.Dir)
	assert.EqualValues(t, 1, s.Misses)
	assert.EqualValues(t, 1, s.Hits)
	assert.Len(t, packFiles(t, opts.Dir), 1)
	assert.DirExists(t, filepath.Join(opts.Dir, "7"))
}

// The builder is killed mid-fill: nothing is servable, a request reading along fails, and the next request builds anew.
func TestCrashDuringFill(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	head := gitRun(t, repo, "rev-parse", "main")

	// a git whose pack-objects sends part of the pack, then hangs
	partial := filepath.Join(t.TempDir(), "git")
	require.NoError(t, os.WriteFile(partial, []byte("#!/bin/sh\nfor a; do if [ \"$a\" = pack-objects ]; then git \"$@\" | head -c 1000; sleep 30; fi; done\nexec git \"$@\"\n"), 0o755))

	exe, err := os.Executable()
	require.NoError(t, err)
	builder := exec.Command(exe, append([]string{"--dir=" + opts.Dir, "--git=" + partial, "--"}, packArgs...)...)
	builder.Dir = repo
	builder.Env = append(os.Environ(), "PACKCACHE_TEST_HOOK=1", "PACKCACHE_TEST_REPO_ID=1")
	builder.Stdin = strings.NewReader(head + "\n")
	builder.Stdout = io.Discard
	builder.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, builder.Start())
	defer func() { _ = syscall.Kill(-builder.Process.Pid, syscall.SIGKILL) }()

	var tmp string
	require.Eventually(t, func() bool {
		matches, _ := filepath.Glob(filepath.Join(opts.Dir, "1", "*"+tmpExt))
		if len(matches) != 1 {
			return false
		}
		fi, err := os.Stat(matches[0])
		tmp = matches[0]
		return err == nil && fi.Size() == 1000
	}, 10*time.Second, 10*time.Millisecond)

	// a request reading along
	type result struct {
		out []byte
		err error
	}
	follower := make(chan result)
	go func() {
		out, err := serve(t, opts, repo, head+"\n")
		follower <- result{out, err}
	}()
	time.Sleep(200 * time.Millisecond)

	require.NoError(t, syscall.Kill(-builder.Process.Pid, syscall.SIGKILL))
	_ = builder.Wait()

	r := <-follower
	require.ErrorIs(t, r.err, errBuildFailed)
	assert.Len(t, r.out, 1000)
	assert.Empty(t, packFiles(t, opts.Dir), "nothing servable")

	// the next request builds a complete pack and replaces the leftover
	out, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	gitIndexPack(t, out)
	assert.Len(t, packFiles(t, opts.Dir), 1)
	assert.NoFileExists(t, tmp)
}

func gitIndexPack(t *testing.T, pack []byte) {
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q", "--bare", ".")
	cmd := exec.Command("git", "index-pack", "--stdin", "--fix-thin")
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(pack)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestStaleFilesRemoved(t *testing.T) {
	opts := testOptions(t)
	dir := filepath.Join(opts.Dir, "3")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for _, name := range []string{"a" + tmpExt, "a" + lockExt, "b" + packExt, "b" + lockExt} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600))
	}
	Evict(opts)
	assert.NoFileExists(t, filepath.Join(dir, "a"+tmpExt))
	assert.NoFileExists(t, filepath.Join(dir, "a"+lockExt))
	assert.FileExists(t, filepath.Join(dir, "b"+packExt))
}

func TestEvictionHonoursMaxSize(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	revs := strings.Fields(gitRun(t, repo, "rev-list", "main"))
	require.Len(t, revs, 5)

	sizes := map[string]int64{}
	for i, rev := range revs {
		out, err := serve(t, opts, repo, rev+"\n")
		require.NoError(t, err)
		sizes[rev] = int64(len(out))
		// distinct last-use times, oldest first
		for _, p := range packFiles(t, opts.Dir) {
			fi, _ := os.Stat(p)
			if time.Since(fi.ModTime()) < time.Minute {
				old := time.Now().Add(time.Duration(i-10) * time.Minute)
				require.NoError(t, os.Chtimes(p, old, old))
			}
		}
	}
	require.Equal(t, 5, GetStats(opts.Dir).Entries)

	// the newest two fit
	opts.MaxSize = sizes[revs[3]] + sizes[revs[4]]
	Evict(opts)
	s := GetStats(opts.Dir)
	assert.LessOrEqual(t, s.Bytes, opts.MaxSize)
	assert.Equal(t, 2, s.Entries)
	assert.EqualValues(t, 3, s.Evictions)

	// the kept ones are the most recently used
	for _, rev := range revs[3:] {
		_, err := serve(t, opts, repo, rev+"\n")
		require.NoError(t, err)
	}
	s = GetStats(opts.Dir)
	assert.EqualValues(t, 2, s.Hits)

	// a pack larger than the cache is served but not kept
	opts.MaxSize = 1
	before := GetStats(opts.Dir)
	out, err := serve(t, opts, repo, revs[0]+"\n")
	require.NoError(t, err)
	assert.Len(t, out, int(sizes[revs[0]]))
	assert.Zero(t, GetStats(opts.Dir).Entries)
	assert.Equal(t, before.Misses+1, GetStats(opts.Dir).Misses)
}

func TestMaxAge(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	opts.MaxAge = time.Hour
	head := gitRun(t, repo, "rev-parse", "main")
	_, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	old := time.Now().Add(-2 * time.Hour)
	p := packFiles(t, opts.Dir)
	require.Len(t, p, 1)
	require.NoError(t, os.Chtimes(p[0], old, old))

	_, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assert.EqualValues(t, 2, GetStats(opts.Dir).Misses, "an entry unused for MAX_AGE is not served")

	require.NoError(t, os.Chtimes(packFiles(t, opts.Dir)[0], old, old))
	Evict(opts)
	assert.Zero(t, GetStats(opts.Dir).Entries)
}

func TestPurge(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	head := gitRun(t, repo, "rev-parse", "main")
	for _, id := range []int64{1, 2} {
		require.NoError(t, Serve(t.Context(), opts, id, repo, packArgs, strings.NewReader(head+"\n"), io.Discard, io.Discard))
	}
	require.Equal(t, 2, GetStats(opts.Dir).Entries)

	n, err := Purge(opts, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.NoDirExists(t, filepath.Join(opts.Dir, "1", "x"))
	assert.Len(t, packFiles(t, opts.Dir), 1)
	assert.Contains(t, packFiles(t, opts.Dir)[0], string(filepath.Separator)+"2"+string(filepath.Separator))

	n, err = Purge(opts, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Zero(t, GetStats(opts.Dir).Entries)
}

func TestWithoutRepoIDOrForeignCommand(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	head := gitRun(t, repo, "rev-parse", "main")
	var out bytes.Buffer
	require.NoError(t, Serve(t.Context(), opts, 0, repo, packArgs, strings.NewReader(head+"\n"), &out, io.Discard))
	assert.True(t, bytes.HasPrefix(out.Bytes(), []byte("PACK")))
	entries, _ := os.ReadDir(opts.Dir)
	assert.Empty(t, entries, "no repository ID, no cache")

	require.Error(t, Serve(t.Context(), opts, 1, repo, []string{"git", "config", "--list"}, strings.NewReader(""), io.Discard, io.Discard))
	require.Error(t, Serve(t.Context(), opts, 1, repo, []string{"sh", "-c", "pack-objects"}, strings.NewReader(""), io.Discard, io.Discard))
	require.Error(t, Serve(t.Context(), opts, 1, repo, []string{"git", "config", "pack-objects"}, strings.NewReader(""), io.Discard, io.Discard))
}
