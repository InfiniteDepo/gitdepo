// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package packcache keeps the packs that `git pack-objects` builds for clones and fetches on local disk, so that
// identical requests are built once ([git.cache], #570, #662). git's upload-pack runs Serve through
// `uploadpack.packObjectsHook`, which gitdepo sets only for the upload-pack runs it starts itself, after the
// permission check.
//
// An entry is keyed by the request (pack-objects' arguments and input: wants, haves, shallow and filter lines), the
// repository's directory and its state (every ref and the pack set), so any push gives new keys and a stale pack is
// never served. The first request of a key builds the pack into <key>.tmp while holding <key>.lock; identical
// requests arriving meanwhile read the file as it grows. The file is synced and renamed to <key>.pack only when
// pack-objects succeeded, so a crash never leaves a partial entry to serve. Entries are removed least recently used
// first above MaxSize, and when unused for MaxAge.
package packcache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Options are the cache's settings, from [git.cache].
type Options struct {
	Dir     string        // the cache directory, on local disk
	MaxSize int64         // bytes of complete entries kept, 0 = no limit
	MaxAge  time.Duration // entries unused for longer are removed, 0 = no limit
	Git     string        // the git executable
}

const (
	packExt  = ".pack"
	tmpExt   = ".tmp"
	lockExt  = ".lock"
	pollWait = 10 * time.Millisecond
)

// errBuildFailed means the build a request was reading along with failed after some of it was sent.
var errBuildFailed = errors.New("the shared pack build failed")

// Serve runs pack-objects for the repository in repoDir: args are the hook's arguments (`git [options] pack-objects
// ...`). It answers from a complete entry, reads along with an identical build in progress, or builds the pack itself
// and stores it. Without a repository ID it runs pack-objects without the cache.
func Serve(ctx context.Context, opts Options, repoID int64, repoDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if !isPackObjects(args) {
		return fmt.Errorf("not a pack-objects command: %q", args)
	}
	input, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	run := func(out io.Writer) error {
		cmd := exec.CommandContext(ctx, opts.Git, args[1:]...)
		cmd.Dir = repoDir
		cmd.Stdin = bytes.NewReader(input)
		cmd.Stdout = out
		cmd.Stderr = stderr
		return cmd.Run()
	}
	if repoID <= 0 {
		return run(stdout)
	}
	key, err := requestKey(ctx, opts.Git, repoDir, args, input)
	if err != nil {
		return run(stdout)
	}
	dir := filepath.Join(opts.Dir, strconv.FormatInt(repoID, 10))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return run(stdout)
	}
	e := entry{base: filepath.Join(dir, key), maxAge: opts.MaxAge}

	for {
		if served, err := e.serveComplete(stdout); served {
			count(opts.Dir, statHits)
			return err
		}
		lock, err := tryLock(e.base+lockExt, true)
		if err != nil {
			return run(stdout)
		}
		if lock != nil {
			served, err := e.serveComplete(stdout)
			if served {
				lock.Close()
				count(opts.Dir, statHits)
				return err
			}
			err = e.build(run, stdout, opts.MaxSize)
			lock.Close()
			count(opts.Dir, statMisses)
			Evict(opts)
			return err
		}
		// another request is building this pack: read along
		f, err := os.Open(e.base + tmpExt)
		if errors.Is(err, fs.ErrNotExist) {
			time.Sleep(pollWait) // not created yet, or just completed
			continue
		} else if err != nil {
			return run(stdout)
		}
		sent, err := e.follow(ctx, f, stdout)
		f.Close()
		if err == nil {
			count(opts.Dir, statHits)
			return nil
		}
		if sent > 0 || !errors.Is(err, errBuildFailed) {
			return err
		}
		// the build failed before this request sent anything: try again, maybe as the builder
	}
}

// isPackObjects reports whether args are what upload-pack passes: `git [--shallow-file <file>] pack-objects ...`.
func isPackObjects(args []string) bool {
	if len(args) < 2 || args[0] != "git" {
		return false
	}
	args = args[1:]
	if len(args) >= 2 && args[0] == "--shallow-file" {
		args = args[2:]
	}
	return len(args) > 0 && args[0] == "pack-objects"
}

type entry struct {
	base   string // <dir>/<key>
	maxAge time.Duration
}

// serveComplete sends the complete entry, if there is one that isn't too old, and marks it used.
func (e entry) serveComplete(stdout io.Writer) (bool, error) {
	f, err := os.Open(e.base + packExt)
	if err != nil {
		return false, nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, nil
	}
	now := time.Now()
	if e.maxAge > 0 && now.Sub(fi.ModTime()) > e.maxAge {
		_ = os.Remove(e.base + packExt)
		return false, nil
	}
	_ = os.Chtimes(e.base+packExt, now, now) // the modification time is the last use
	_, err = io.Copy(stdout, f)
	return true, err
}

// build runs pack-objects into <key>.tmp and the caller's stdout, and stores the entry if it succeeded. A failure
// to write the file (a full disk) never fails the caller's request, nor does a caller that stopped reading stop the
// build, which others may be reading along.
func (e entry) build(run func(io.Writer) error, stdout io.Writer, maxSize int64) error {
	tmp := e.base + tmpExt
	_ = os.Remove(tmp) // left by a build that crashed: readers of that file see a new file at the name and give up
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return run(stdout)
	}
	tee := &teeWriter{file: f, out: stdout}
	err = run(tee)
	if err == nil && tee.fileErr == nil && (maxSize <= 0 || tee.n <= maxSize) {
		if err = f.Sync(); err == nil {
			if err = f.Close(); err == nil {
				if err = os.Rename(tmp, e.base+packExt); err == nil {
					return tee.outErr
				}
			}
		}
		_ = os.Remove(tmp)
		return tee.outErr
	}
	f.Close()
	_ = os.Remove(tmp)
	if err != nil {
		return err
	}
	return tee.outErr
}

// follow sends the build in progress in f as it grows, until the builder renamed it into place (complete) or
// released its lock without doing so (failed).
func (e entry) follow(ctx context.Context, f *os.File, stdout io.Writer) (int64, error) {
	var sent int64
	buf := make([]byte, 64*1024)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			if _, werr := stdout.Write(buf[:n]); werr != nil {
				return sent, werr
			}
			sent += int64(n)
		}
		if err == nil {
			continue
		}
		if err != io.EOF {
			return sent, err
		}
		if e.isComplete(f) {
			n, err := io.Copy(stdout, f)
			return sent + n, err
		}
		if lock, _ := tryLock(e.base+lockExt, false); lock != nil {
			lock.Close()
			if e.isComplete(f) { // renamed just before the lock was released
				n, err := io.Copy(stdout, f)
				return sent + n, err
			}
			return sent, errBuildFailed
		}
		select {
		case <-ctx.Done():
			return sent, ctx.Err()
		case <-time.After(pollWait):
		}
	}
}

// isComplete reports whether f, opened as <key>.tmp, is now the entry: the builder renames it only after writing it all.
func (e entry) isComplete(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	done, err := os.Stat(e.base + packExt)
	return err == nil && os.SameFile(fi, done)
}

type teeWriter struct {
	file            *os.File
	out             io.Writer
	n               int64
	fileErr, outErr error
}

func (t *teeWriter) Write(p []byte) (int, error) {
	if t.fileErr == nil {
		_, t.fileErr = t.file.Write(p)
	}
	if t.outErr == nil {
		_, t.outErr = t.out.Write(p)
	}
	t.n += int64(len(p))
	if t.fileErr != nil && t.outErr != nil {
		return 0, t.outErr
	}
	return len(p), nil
}

// requestKey hashes everything the pack depends on: the request, the repository and its state.
func requestKey(ctx context.Context, git, repoDir string, args []string, input []byte) (string, error) {
	cmd := exec.CommandContext(ctx, git, "for-each-ref", "--format=%(objectname) %(refname)")
	cmd.Dir = repoDir
	refs, err := cmd.Output()
	if err != nil {
		return "", err
	}
	packs, err := filepath.Glob(filepath.Join(repoDir, "objects", "pack", "*.pack"))
	if err != nil {
		return "", err
	}
	absDir, err := filepath.Abs(repoDir)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	field := func(b []byte) {
		_ = binary.Write(h, binary.BigEndian, uint64(len(b)))
		h.Write(b)
	}
	field([]byte("gitdepo pack cache v1"))
	field([]byte(absDir))
	field([]byte(strings.Join(args, "\x00")))
	field(input)
	field(refs)
	for _, p := range packs { // Glob sorts them
		field([]byte(filepath.Base(p)))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type entryInfo struct {
	path string
	size int64
	used time.Time
}

func listEntries(dir string) ([]entryInfo, error) {
	var entries []entryInfo
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, packExt) {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil // removed meanwhile
		}
		entries = append(entries, entryInfo{path: path, size: fi.Size(), used: fi.ModTime()})
		return nil
	})
	return entries, err
}

// Evict removes the entries unused for longer than MaxAge, then the least recently used ones until the complete
// entries take at most MaxSize, and files a crashed build left. A request reading an entry keeps its open file.
func Evict(opts Options) {
	lock, err := tryLock(filepath.Join(opts.Dir, "evict"+lockExt), true)
	if err != nil || lock == nil {
		return // another process is evicting
	}
	defer lock.Close()
	removeStale(opts.Dir)
	entries, err := listEntries(opts.Dir)
	if err != nil {
		return
	}
	slices.SortFunc(entries, func(a, b entryInfo) int { return a.used.Compare(b.used) })
	var total int64
	for _, e := range entries {
		total += e.size
	}
	var evicted uint64
	for _, e := range entries {
		tooOld := opts.MaxAge > 0 && time.Since(e.used) > opts.MaxAge
		if !tooOld && (opts.MaxSize <= 0 || total <= opts.MaxSize) {
			continue
		}
		if os.Remove(e.path) == nil {
			evicted++
		}
		total -= e.size
	}
	if evicted > 0 {
		add(opts.Dir, statEvictions, evicted)
	}
}

// removeStale removes the temporary files and locks of builds that no process holds: a crash left them.
func removeStale(dir string) {
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, lockExt) || filepath.Dir(path) == filepath.Clean(dir) {
			return nil
		}
		base := strings.TrimSuffix(path, lockExt)
		lock, err := tryLock(path, true)
		if err != nil || lock == nil {
			return nil // a build is running
		}
		_ = os.Remove(base + tmpExt)
		if _, err := os.Stat(base + packExt); errors.Is(err, fs.ErrNotExist) {
			_ = os.Remove(path)
		}
		lock.Close()
		return nil
	})
}

// Purge removes the complete entries of one repository (repoID > 0) or of all. Builds in progress are left alone:
// they are of the repository's current state.
func Purge(opts Options, repoID int64) (int, error) {
	dir := opts.Dir
	if repoID > 0 {
		dir = filepath.Join(dir, strconv.FormatInt(repoID, 10))
	}
	entries, err := listEntries(dir)
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, e := range entries {
		if err := os.Remove(e.path); err == nil {
			removed++
		} else if !errors.Is(err, fs.ErrNotExist) {
			return removed, err
		}
	}
	removeStale(dir)
	return removed, nil
}

// Stats are the cache's counters, kept across processes in <dir>/stats, and its current content.
type Stats struct {
	Hits, Misses, Evictions uint64
	Bytes                   int64
	Entries                 int
}

const (
	statHits = iota
	statMisses
	statEvictions
	statCount
)

// GetStats reads the counters and measures the entries.
func GetStats(dir string) Stats {
	var s Stats
	if b, err := os.ReadFile(filepath.Join(dir, "stats")); err == nil && len(b) == 8*statCount {
		s.Hits = binary.BigEndian.Uint64(b[0:])
		s.Misses = binary.BigEndian.Uint64(b[8:])
		s.Evictions = binary.BigEndian.Uint64(b[16:])
	}
	entries, _ := listEntries(dir)
	for _, e := range entries {
		s.Bytes += e.size
	}
	s.Entries = len(entries)
	return s
}

func count(dir string, stat int) { add(dir, stat, 1) }

// add updates a counter under an exclusive lock of the stats file. Counting is best effort.
func add(dir string, stat int, n uint64) {
	f, err := os.OpenFile(filepath.Join(dir, "stats"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	if lockFile(f, true, true) != nil {
		return
	}
	b := make([]byte, 8*statCount)
	if k, _ := f.ReadAt(b, 0); k != len(b) {
		clear(b)
	}
	binary.BigEndian.PutUint64(b[8*stat:], binary.BigEndian.Uint64(b[8*stat:])+n)
	_, _ = f.WriteAt(b, 0)
}

// tryLock takes an exclusive or shared lock of path without waiting: nil if another process holds a conflicting one.
func tryLock(path string, exclusive bool) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := lockFile(f, exclusive, false); err != nil {
		f.Close()
		if errors.Is(err, errLocked) {
			return nil, nil //nolint:nilnil // nil, nil = held by another process
		}
		return nil, err
	}
	// removeStale unlinks a lock file while holding it: a lock of a file that is no longer at path counts for nothing
	fi, err := f.Stat()
	if err == nil {
		var now os.FileInfo
		if now, err = os.Stat(path); err == nil && !os.SameFile(fi, now) {
			err = errLocked
		}
	}
	if err != nil {
		f.Close()
		if errors.Is(err, errLocked) || errors.Is(err, fs.ErrNotExist) {
			return tryLock(path, exclusive)
		}
		return nil, err
	}
	return f, nil
}
