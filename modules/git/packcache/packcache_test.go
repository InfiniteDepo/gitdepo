// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

//go:build unix

package packcache

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With PACKCACHE_TEST_HOOK set, the test binary is the hook command `hook pack-objects`, as gitdepo-hook is: the
// requests of TestCloneThroughHook and the subprocess tests, and every builder.
func TestMain(m *testing.M) {
	if os.Getenv("PACKCACHE_TEST_HOOK") != "" {
		if after := os.Getenv("PACKCACHE_TEST_FAIL_AFTER"); after != "" {
			limit, _ := strconv.ParseInt(after, 10, 64)
			failWrite = func(written int64) error {
				if written >= limit {
					return syscall.ENOSPC
				}
				return nil
			}
		}
		repoID, _ := strconv.ParseInt(os.Getenv("PACKCACHE_TEST_REPO_ID"), 10, 64)
		exe, _ := os.Executable()
		if err := Main(context.Background(), []string{exe}, os.Args[1:], repoID); err != nil {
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
		require.NoError(t, os.WriteFile(filepath.Join(work, "r"+strconv.Itoa(i)), []byte(strings.Repeat(strconv.Itoa(i*7919), 20000)), 0o644))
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

func testExe(t *testing.T) string {
	exe, err := os.Executable()
	require.NoError(t, err)
	return exe
}

// testOptions are the options of an in-process request: its builder is this test binary.
func testOptions(t *testing.T) Options {
	opts := Options{Dir: t.TempDir(), Git: "git"}
	setBuilder(t, &opts)
	return opts
}

// setBuilder (re)sets the builder after a change of opts.
func setBuilder(t *testing.T, opts *Options, env ...string) {
	build := builderCommand([]string{testExe(t)}, *opts)
	opts.Builder = func(base string, args []string) *exec.Cmd {
		cmd := build(base, args)
		cmd.Env = append(append(os.Environ(), "PACKCACHE_TEST_HOOK=1"), env...)
		return cmd
	}
}

func serveTo(t *testing.T, opts Options, repo, input string, out io.Writer) error {
	return Serve(t.Context(), opts, 1, repo, packArgs, strings.NewReader(input), out, io.Discard)
}

func serve(t *testing.T, opts Options, repo, input string) ([]byte, error) {
	var out bytes.Buffer
	err := serveTo(t, opts, repo, input, &out)
	return out.Bytes(), err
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

func tmpFiles(t *testing.T, dir string) []string {
	matches, err := filepath.Glob(filepath.Join(dir, "*", "*"+tmpExt))
	require.NoError(t, err)
	return matches
}

// assertPack checks that pack is a complete pack git accepts.
func assertPack(t *testing.T, pack []byte) {
	t.Helper()
	require.True(t, bytes.HasPrefix(pack, []byte("PACK")), "a pack")
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q", "--bare", ".")
	cmd := exec.Command("git", "index-pack", "--stdin", "--fix-thin")
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(pack)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

// gate is a client that reads nothing until it is opened.
type gate struct {
	open chan struct{}
	once sync.Once
	buf  bytes.Buffer
}

func newGate() *gate { return &gate{open: make(chan struct{})} }

func (g *gate) Write(p []byte) (int, error) {
	<-g.open
	return g.buf.Write(p)
}

func (g *gate) Open() { g.once.Do(func() { close(g.open) }) }

// hookProcess starts a request as its own process (the hook as upload-pack runs it) in its own process group.
func hookProcess(t *testing.T, opts Options, repo, input string, stdout io.Writer) *exec.Cmd {
	cmd := exec.Command(testExe(t), "--dir="+opts.Dir, "--max-size="+strconv.FormatInt(opts.MaxSize, 10), "--git="+opts.Git, "--")
	cmd.Args = append(cmd.Args, packArgs...)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "PACKCACHE_TEST_HOOK=1", "PACKCACHE_TEST_REPO_ID=1")
	cmd.Stdin = strings.NewReader(input)
	cmd.Stdout = stdout
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	return cmd
}

// waitIdle waits until no build of the cache runs.
func waitIdle(t *testing.T, dir string) {
	t.Helper()
	require.Eventually(t, func() bool {
		locks, _ := filepath.Glob(filepath.Join(dir, "*", "*"+lockExt))
		for _, l := range locks {
			f, err := lockPath(l, true, false, false)
			if err == nil && f == nil {
				return false
			}
			if f != nil {
				f.Close()
			}
		}
		return true
	}, 10*time.Second, 10*time.Millisecond)
}

func TestHitIsByteIdentical(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	head := gitRun(t, repo, "rev-parse", "main")

	first, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assertPack(t, first)
	waitIdle(t, opts.Dir)
	second, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assert.Equal(t, first, second)

	s := GetStats(opts.Dir)
	assert.EqualValues(t, 1, s.Misses)
	assert.EqualValues(t, 1, s.Hits)
	assert.Equal(t, 1, s.Entries)
	assert.EqualValues(t, len(first), s.Bytes)
	fi, err := os.Stat(packFiles(t, opts.Dir)[0])
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(modeComplete), fi.Mode().Perm())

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
	waitIdle(t, opts.Dir)

	// the same request after a push: the ref state changed, so the old entry is never served
	commit(t, repo, "pushed")
	_, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	s := GetStats(opts.Dir)
	assert.EqualValues(t, 2, s.Misses)
	assert.Zero(t, s.Hits)
	waitIdle(t, opts.Dir)

	// so does a ref update that adds no objects (a tag: --include-tag answers change)
	gitRun(t, repo, "tag", "v1", head)
	_, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assert.EqualValues(t, 3, GetStats(opts.Dir).Misses)
	waitIdle(t, opts.Dir)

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
	setBuilder(t, &opts)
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
	assertPack(t, outs[0])
	s := GetStats(opts.Dir)
	assert.EqualValues(t, 1, s.Misses, "one build")
	assert.EqualValues(t, n-1, s.Hits)
	waitIdle(t, opts.Dir)
	assert.Equal(t, 1, GetStats(opts.Dir).Entries)
}

// A real clone through git upload-pack with the hook, as gitdepo runs it.
func TestCloneThroughHook(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	exe := testExe(t)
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
	waitIdle(t, opts.Dir)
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
	opts.Git = partial
	setBuilder(t, &opts)

	type result struct {
		out []byte
		err error
	}
	reader := make(chan result)
	go func() {
		out, err := serve(t, opts, repo, head+"\n")
		reader <- result{out, err}
	}()
	require.Eventually(t, func() bool {
		tmps := tmpFiles(t, opts.Dir)
		if len(tmps) != 1 {
			return false
		}
		fi, err := os.Stat(tmps[0])
		return err == nil && fi.Size() == 1000
	}, 10*time.Second, 10*time.Millisecond)

	// the builder is the process of this cache's directory with --build
	out, err := exec.Command("pkill", "-KILL", "-f", "--", "--dir="+opts.Dir+" .*--build=").CombinedOutput()
	require.NoError(t, err, "%s", out)

	r := <-reader
	require.ErrorIs(t, r.err, errBuildFailed)
	assert.Len(t, r.out, 1000)
	assert.Empty(t, packFiles(t, opts.Dir), "nothing servable")

	// the next request builds a complete pack and replaces the leftover
	opts.Git = "git"
	setBuilder(t, &opts)
	out, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assertPack(t, out)
	waitIdle(t, opts.Dir)
	assert.Len(t, packFiles(t, opts.Dir), 1)
	assert.Empty(t, tmpFiles(t, opts.Dir))
}

// 1a: a pack larger than MAX_SIZE (its estimate was not) is served to every request reading it, and not kept.
func TestLargerThanMaxSize(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	opts.Git = slowGit(t, "0.3")
	opts.MaxSize = 1
	setBuilder(t, &opts)
	head := gitRun(t, repo, "rev-parse", "main")
	defer func(f func(string) int64) { estimateSize = f }(estimateSize)
	estimateSize = func(string) int64 { return 0 }

	outs := make([][]byte, 4)
	errs := make([]error, 4)
	var wg sync.WaitGroup
	for i := range outs {
		wg.Go(func() { outs[i], errs[i] = serve(t, opts, repo, head+"\n") })
	}
	wg.Wait()
	for i := range outs {
		require.NoError(t, errs[i])
		assert.Equal(t, outs[0], outs[i])
	}
	assertPack(t, outs[0])
	assert.EqualValues(t, 1, GetStats(opts.Dir).Misses, "one build")
	waitIdle(t, opts.Dir)
	assert.Empty(t, packFiles(t, opts.Dir))
	assert.Empty(t, tmpFiles(t, opts.Dir))
	assert.Zero(t, GetStats(opts.Dir).Evictions, "not kept, rather than kept and evicted")
}

// The build file of a builder that was killed takes disk space: a build refused for space removes such leftovers
// and measures again, rather than waiting for the next eviction.
func TestStaleBuildFreesSpaceForAdmission(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	head := gitRun(t, repo, "rev-parse", "main")
	estimate := estimatePack(repo)
	dir := filepath.Join(opts.Dir, "6")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	stale := filepath.Join(dir, "x"+tmpExt)
	require.NoError(t, os.WriteFile(stale, make([]byte, 1<<20), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "x"+lockExt), nil, 0o600)) // nobody holds it
	defer func(f func(string) (int64, bool)) { diskFree = f }(diskFree)
	diskFree = func(string) (int64, bool) {
		free := int64(minFreeDisk) + estimate + 1<<20 - 1
		if fi, err := os.Stat(stale); err == nil {
			free -= allocated(fi)
		}
		return free, true
	}

	out, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assertPack(t, out)
	assert.NoFileExists(t, stale)
	assert.EqualValues(t, 1, GetStats(opts.Dir).Misses, "built once the leftover was removed")
	waitIdle(t, opts.Dir)
}

// A pack estimated larger than MAX_SIZE is never built: it wouldn't be kept, and it could fill the cache disk.
func TestEstimateLargerThanMaxSize(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	estimate := estimatePack(repo)
	require.Positive(t, estimate)
	opts.MaxSize = estimate - 1
	setBuilder(t, &opts)
	head := gitRun(t, repo, "rev-parse", "main")
	out, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assertPack(t, out)
	assert.Zero(t, GetStats(opts.Dir).Misses, "no build")
	assert.Empty(t, tmpFiles(t, opts.Dir))

	opts.MaxSize = estimate
	setBuilder(t, &opts)
	_, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assert.EqualValues(t, 1, GetStats(opts.Dir).Misses)
	waitIdle(t, opts.Dir)
}

// 1b and 2: a request whose client reads nothing doesn't hold up another, and still gets the whole pack after the
// entry was purged and evicted.
func TestStoppedReaderAndPurgeAfterCompletion(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	opts.Git = slowGit(t, "0.3")
	setBuilder(t, &opts)
	head := gitRun(t, repo, "rev-parse", "main")

	stopped := newGate()
	defer stopped.Open()
	stoppedErr := make(chan error, 1)
	go func() { stoppedErr <- serveTo(t, opts, repo, head+"\n", stopped) }()
	require.Eventually(t, func() bool { return len(tmpFiles(t, opts.Dir)) == 1 }, 10*time.Second, 5*time.Millisecond)

	start := time.Now()
	second, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assertPack(t, second)
	assert.Less(t, time.Since(start), 10*time.Second)
	waitIdle(t, opts.Dir) // the build finished although the first client read nothing
	require.Len(t, packFiles(t, opts.Dir), 1)

	n, err := Purge(opts, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	opts.MaxSize = 1
	Evict(opts)

	stopped.Open()
	require.NoError(t, <-stoppedErr)
	assert.Equal(t, second, stopped.buf.Bytes())
}

// 1c: a write error on the cache disk abandons the build; a request that sent nothing runs pack-objects itself.
func TestCacheDiskWriteError(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	setBuilder(t, &opts, "PACKCACHE_TEST_FAIL_AFTER=0")
	head := gitRun(t, repo, "rev-parse", "main")

	out, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assertPack(t, out)
	waitIdle(t, opts.Dir)
	assert.Empty(t, packFiles(t, opts.Dir))
	assert.Empty(t, tmpFiles(t, opts.Dir))
	require.FileExists(t, filepath.Join(opts.Dir, noSpaceFile))
	log, err := os.ReadFile(filepath.Join(opts.Dir, builderLog))
	require.NoError(t, err)
	assert.Contains(t, string(log), "no space left on device", "the builder's error is in its log")
	assert.EqualValues(t, 1, GetStats(opts.Dir).Misses)

	// the disk was full: for a while no build starts, so the next request (here its builder would work) runs
	// uncached and succeeds, rather than failing again mid-build
	setBuilder(t, &opts)
	out, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assertPack(t, out)
	assert.EqualValues(t, 1, GetStats(opts.Dir).Misses, "no build")
	assert.Empty(t, tmpFiles(t, opts.Dir))

	old := time.Now().Add(-noSpaceWait)
	require.NoError(t, os.Chtimes(filepath.Join(opts.Dir, noSpaceFile), old, old))
	_, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assert.EqualValues(t, 2, GetStats(opts.Dir).Misses, "builds again")
	waitIdle(t, opts.Dir)
	assert.Len(t, packFiles(t, opts.Dir), 1)
}

// No build starts unless the cache disk keeps max(1 GiB, MaxSize/10) free besides the pack's estimate, so a pack
// larger than the free space never fails a clone: the request runs uncached.
func TestLowDiskSpace(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	head := gitRun(t, repo, "rev-parse", "main")
	estimate := estimatePack(repo)
	var asked string
	defer func(f func(string) (int64, bool)) { diskFree = f }(diskFree)
	free := func(n int64) {
		diskFree = func(dir string) (int64, bool) {
			asked = dir
			return n, true
		}
	}
	misses := func() uint64 { return GetStats(opts.Dir).Misses }

	free(minFreeDisk + estimate - 1)
	out, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assertPack(t, out)
	assert.Equal(t, opts.Dir, asked)
	assert.Zero(t, misses(), "the pack doesn't fit")
	assert.Empty(t, tmpFiles(t, opts.Dir))

	opts.MaxSize = 100 * minFreeDisk
	setBuilder(t, &opts)
	free(10*minFreeDisk + estimate - 1)
	_, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assert.Zero(t, misses(), "under MaxSize/10 besides the pack")

	free(10*minFreeDisk + estimate)
	_, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assert.EqualValues(t, 1, misses())
	waitIdle(t, opts.Dir)
}

// No build starts while the entries, the builds in progress and its estimate take more than MaxSize after an
// eviction: the disk holds at most about MaxSize, however many slots there are.
func TestBuildsBoundedByMaxSize(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	head := gitRun(t, repo, "rev-parse", "main")
	estimate := estimatePack(repo)
	dir := filepath.Join(opts.Dir, "5")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	// a build in progress elsewhere, holding its lock, and an entry eviction may remove, each of the estimate's size
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a"+tmpExt), make([]byte, estimate), 0o600))
	lock, err := lockPath(filepath.Join(dir, "a"+lockExt), true, false, true)
	require.NoError(t, err)
	defer lock.Close()
	entry := filepath.Join(dir, "b"+packExt)
	require.NoError(t, os.WriteFile(entry, make([]byte, estimate), 0o400))

	opts.MaxSize = 2*estimate - 1 // the build in progress and this one are over it
	setBuilder(t, &opts)
	out, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assertPack(t, out)
	assert.Zero(t, GetStats(opts.Dir).Misses, "no build")
	assert.Empty(t, packFiles(t, opts.Dir))

	require.NoError(t, os.WriteFile(entry, make([]byte, estimate), 0o400))
	opts.MaxSize = 2 * estimate
	setBuilder(t, &opts)
	out, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assertPack(t, out)
	assert.EqualValues(t, 1, GetStats(opts.Dir).Misses, "the eviction made room for it")
	assert.NoFileExists(t, entry)
	lock.Close()
	waitIdle(t, opts.Dir)
}

// Builds that start at once count each other at their estimates (admitted under one lock, the estimate recorded
// and allocated before the first byte), so simultaneous misses can't overrun MaxSize.
func TestSimultaneousMissesShareMaxSize(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	opts.Git = slowGit(t, "1")
	estimate := estimatePack(repo)
	opts.MaxSize = 2*estimate + estimate/2
	setBuilder(t, &opts)
	revs := strings.Fields(gitRun(t, repo, "rev-list", "main"))
	require.Len(t, revs, 5)

	errs := make([]error, len(revs))
	var wg sync.WaitGroup
	for i, rev := range revs {
		wg.Go(func() {
			var out bytes.Buffer
			errs[i] = serveTo(t, opts, repo, rev+"\n", &out)
		})
	}
	require.Eventually(t, func() bool { return len(tmpFiles(t, opts.Dir)) == 2 }, 10*time.Second, 5*time.Millisecond)
	if runtime.GOOS == "linux" { // allocated up front where the file system can
		fi, err := os.Stat(tmpFiles(t, opts.Dir)[0])
		require.NoError(t, err)
		assert.GreaterOrEqual(t, allocated(fi), estimate)
		assert.Zero(t, fi.Size(), "readers go by the size")
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	assert.EqualValues(t, 2, GetStats(opts.Dir).Misses, "two builds fit, the others ran uncached")
	waitIdle(t, opts.Dir)
	for _, p := range packFiles(t, opts.Dir) {
		fi, err := os.Stat(p)
		require.NoError(t, err)
		assert.LessOrEqual(t, allocated(fi), fi.Size()+64*1024, "the allocation beyond the pack is freed")
	}
}

// The build file is created 0600 whatever the umask, so a umask can't make a build in progress look complete.
func TestBuildFileModeIgnoresUmask(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	opts.Git = slowGit(t, "0.5")
	setBuilder(t, &opts)
	head := gitRun(t, repo, "rev-parse", "main")
	require.NoError(t, os.MkdirAll(filepath.Join(opts.Dir, "1"), 0o700)) // directories need the write bit
	umask := syscall.Umask(0o277)
	defer syscall.Umask(umask)

	done := make(chan error, 1)
	var out bytes.Buffer
	go func() { done <- serveTo(t, opts, repo, head+"\n", &out) }()
	require.Eventually(t, func() bool { return len(tmpFiles(t, opts.Dir)) == 1 }, 10*time.Second, 5*time.Millisecond)
	fi, err := os.Stat(tmpFiles(t, opts.Dir)[0])
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	require.NoError(t, <-done)
	syscall.Umask(umask)
	assertPack(t, out.Bytes())
	waitIdle(t, opts.Dir)
}

// pack-objects dies with its builder (Linux: parent-death signal), so a killed builder leaves no orphan running.
func TestPackObjectsDiesWithBuilder(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("parent-death signal is Linux only")
	}
	repo := newRepo(t)
	opts := testOptions(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	fake := filepath.Join(t.TempDir(), "git")
	require.NoError(t, os.WriteFile(fake, []byte("#!/bin/sh\nfor a; do if [ \"$a\" = pack-objects ]; then echo $$ > "+pidFile+"; exec sleep 30; fi; done\nexec git \"$@\"\n"), 0o755))
	opts.Git = fake
	head := gitRun(t, repo, "rev-parse", "main")
	hookProcess(t, opts, repo, head+"\n", io.Discard)

	var pid int
	require.Eventually(t, func() bool {
		b, err := os.ReadFile(pidFile)
		pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && pid > 0
	}, 10*time.Second, 10*time.Millisecond)
	killed, err := exec.Command("pkill", "-KILL", "-f", "--", "--dir="+opts.Dir+" .*--build=").CombinedOutput()
	require.NoError(t, err, "%s", killed)
	assert.Eventually(t, func() bool {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		return err != nil || strings.Contains(string(stat), ") Z ") // gone, or a zombie waiting for its reaper
	}, 10*time.Second, 10*time.Millisecond)
}

// The server evicts every evictInterval, also while no request comes.
func TestRunEvictions(t *testing.T) {
	opts := testOptions(t)
	opts.MaxAge = time.Hour
	stale := filepath.Join(opts.Dir, "9", "x"+packExt)
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o700))
	require.NoError(t, os.WriteFile(stale, nil, 0o400))
	old := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(stale, old, old))

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		RunEvictions(ctx, opts)
		close(done)
	}()
	require.Eventually(t, func() bool { _, err := os.Stat(stale); return err != nil }, 10*time.Second, 10*time.Millisecond)
	cancel()
	<-done
}

// 1d: the client of the request that started the build goes away (upload-pack's process group gets SIGTERM): the
// build goes on for the others.
func TestBuilderSurvivesStartersCancel(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	opts.Git = slowGit(t, "0.5")
	setBuilder(t, &opts)
	head := gitRun(t, repo, "rev-parse", "main")

	first := hookProcess(t, opts, repo, head+"\n", io.Discard)
	require.Eventually(t, func() bool { return len(tmpFiles(t, opts.Dir)) == 1 }, 10*time.Second, 5*time.Millisecond)

	other := make(chan error, 1)
	var out bytes.Buffer
	go func() { other <- serveTo(t, opts, repo, head+"\n", &out) }()
	time.Sleep(100 * time.Millisecond) // reading along
	require.NoError(t, syscall.Kill(-first.Process.Pid, syscall.SIGTERM))

	require.NoError(t, <-other)
	assertPack(t, out.Bytes())
	waitIdle(t, opts.Dir)
	assert.Len(t, packFiles(t, opts.Dir), 1)
	assert.EqualValues(t, 1, GetStats(opts.Dir).Misses)
}

// 3: a build nobody reads any more stops, and leaves nothing.
func TestBuildStopsWithoutReaders(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	opts.Git = slowGit(t, "30")
	setBuilder(t, &opts)
	head := gitRun(t, repo, "rev-parse", "main")

	reader := hookProcess(t, opts, repo, head+"\n", io.Discard)
	require.Eventually(t, func() bool { return len(tmpFiles(t, opts.Dir)) == 1 }, 10*time.Second, 5*time.Millisecond)
	tmp := tmpFiles(t, opts.Dir)[0]
	time.Sleep(3 * readerCheck)
	require.FileExists(t, tmp, "the build runs while someone reads it")

	require.NoError(t, syscall.Kill(-reader.Process.Pid, syscall.SIGKILL))
	start := time.Now()
	waitIdle(t, opts.Dir)
	assert.Less(t, time.Since(start), 5*time.Second, "not the 30 s pack-objects takes")
	assert.NoFileExists(t, tmp)
	assert.Empty(t, packFiles(t, opts.Dir))
}

// 3: the node runs at most GOMAXPROCS builds; over that, requests run pack-objects themselves.
func TestBuildSlots(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	var held []*os.File
	for {
		slot := takeSlot(opts.Dir)
		if slot == nil {
			break
		}
		held = append(held, slot)
	}
	require.NotEmpty(t, held)
	head := gitRun(t, repo, "rev-parse", "main")
	out, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assertPack(t, out)
	assert.Zero(t, GetStats(opts.Dir).Misses, "no build")
	assert.Empty(t, packFiles(t, opts.Dir))
	for _, slot := range held {
		slot.Close()
	}
}

func TestStaleFilesRemoved(t *testing.T) {
	opts := testOptions(t)
	dir := filepath.Join(opts.Dir, "3")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for _, name := range []string{"a" + tmpExt, "a" + lockExt, "a" + readersExt, "b" + packExt, "b" + lockExt} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600))
	}
	Evict(opts)
	assert.NoFileExists(t, filepath.Join(dir, "a"+tmpExt))
	assert.NoFileExists(t, filepath.Join(dir, "a"+lockExt))
	assert.NoFileExists(t, filepath.Join(dir, "a"+readersExt))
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
		waitIdle(t, opts.Dir)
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
	setBuilder(t, &opts)
	for _, rev := range revs[3:] {
		_, err := serve(t, opts, repo, rev+"\n")
		require.NoError(t, err)
	}
	assert.EqualValues(t, 2, GetStats(opts.Dir).Hits)
}

// 4: builds in progress count towards MAX_SIZE, so the cache disk holds at most about MAX_SIZE.
func TestEvictionCountsBuildsInProgress(t *testing.T) {
	opts := testOptions(t)
	dir := filepath.Join(opts.Dir, "5")
	require.NoError(t, os.MkdirAll(dir, 0o700))
	for i, name := range []string{"a", "b"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+packExt), make([]byte, 100), 0o400))
		old := time.Now().Add(time.Duration(i-10) * time.Minute)
		require.NoError(t, os.Chtimes(filepath.Join(dir, name+packExt), old, old))
	}
	// a build in progress, holding its lock
	require.NoError(t, os.WriteFile(filepath.Join(dir, "c"+tmpExt), make([]byte, 150), 0o600))
	lock, err := lockPath(filepath.Join(dir, "c"+lockExt), true, false, true)
	require.NoError(t, err)
	defer lock.Close()

	opts.MaxSize = 260
	Evict(opts)
	assert.Equal(t, 1, GetStats(opts.Dir).Entries, "100 + 150 fit, not 200 + 150")
	assert.FileExists(t, filepath.Join(dir, "b"+packExt), "the least recently used goes first")
	assert.FileExists(t, filepath.Join(dir, "c"+tmpExt), "a build in progress is never evicted")
}

func TestMaxAge(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	opts.MaxAge = time.Hour
	setBuilder(t, &opts)
	head := gitRun(t, repo, "rev-parse", "main")
	_, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	waitIdle(t, opts.Dir)
	old := time.Now().Add(-2 * time.Hour)
	p := packFiles(t, opts.Dir)
	require.Len(t, p, 1)
	require.NoError(t, os.Chtimes(p[0], old, old))

	_, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assert.EqualValues(t, 2, GetStats(opts.Dir).Misses, "an entry unused for MAX_AGE is not served")
	waitIdle(t, opts.Dir)

	require.NoError(t, os.Chtimes(packFiles(t, opts.Dir)[0], old, old))
	Evict(opts)
	assert.Zero(t, GetStats(opts.Dir).Entries)
}

// Hits run the eviction too, at most once per evictInterval.
func TestEvictionOnHits(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	head := gitRun(t, repo, "rev-parse", "main")
	_, err := serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	waitIdle(t, opts.Dir)

	stale := filepath.Join(opts.Dir, "9", "x"+packExt)
	require.NoError(t, os.MkdirAll(filepath.Dir(stale), 0o700))
	require.NoError(t, os.WriteFile(stale, nil, 0o400))
	old := time.Now().Add(-2 * time.Hour)
	require.NoError(t, os.Chtimes(stale, old, old))
	opts.MaxAge = time.Hour

	_, err = serve(t, opts, repo, head+"\n") // the build's eviction just ran
	require.NoError(t, err)
	assert.FileExists(t, stale)

	evictLock := filepath.Join(opts.Dir, "evict"+lockExt)
	require.NoError(t, os.Chtimes(evictLock, old, old))
	_, err = serve(t, opts, repo, head+"\n")
	require.NoError(t, err)
	assert.NoFileExists(t, stale)
}

func TestPurge(t *testing.T) {
	repo := newRepo(t)
	opts := testOptions(t)
	head := gitRun(t, repo, "rev-parse", "main")
	for _, id := range []int64{1, 2} {
		require.NoError(t, Serve(t.Context(), opts, id, repo, packArgs, strings.NewReader(head+"\n"), io.Discard, io.Discard))
		waitIdle(t, opts.Dir)
	}
	require.Equal(t, 2, GetStats(opts.Dir).Entries)

	n, err := Purge(opts, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Len(t, packFiles(t, opts.Dir), 1)
	assert.Contains(t, packFiles(t, opts.Dir)[0], string(filepath.Separator)+"2"+string(filepath.Separator))

	// a purge only removes files: it never creates one (it may run as another OS user)
	before, _ := os.ReadDir(filepath.Join(opts.Dir, "2"))
	n, err = Purge(opts, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	after, _ := os.ReadDir(filepath.Join(opts.Dir, "2"))
	assert.Len(t, after, len(before)-1)
	assert.Zero(t, GetStats(opts.Dir).Entries)

	// a repository that was deleted or moved: its directory goes too
	require.NoError(t, PurgeRepo(opts, 2))
	assert.NoDirExists(t, filepath.Join(opts.Dir, "2"))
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
