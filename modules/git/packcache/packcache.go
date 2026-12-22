// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package packcache keeps the packs that `git pack-objects` builds for clones and fetches on local disk, so that
// identical requests are built once ([git.cache], #570, #662). git's upload-pack runs Serve through
// `uploadpack.packObjectsHook`, which gitdepo sets only for the upload-pack runs it starts itself, after the
// permission check.
//
// An entry is keyed by the request (pack-objects' arguments and input: wants, haves, shallow and filter lines), the
// repository's directory and its state (every ref and the pack set), so any push gives new keys and a stale pack is
// never served.
//
// The first request of a key starts a builder: a separate process in its own session (Build), so that no client's
// cancel stops it, holding <key>.lock and one of the node's build slots. It runs pack-objects into <key>.tmp only,
// so the build runs at disk speed whoever reads it. Every request, the one that started it included, reads the file
// as it grows, holding a shared lock of <key>.readers; a build nobody reads any more stops. The builder marks the
// file itself when it ends: mode 0400 when complete (then renamed to <key>.pack, unless larger than MaxSize), 0200
// when it failed or stopped. So readers never depend on the file's name, and a crash never leaves anything to serve.
// Entries are removed least recently used first above MaxSize, and when unused for MaxAge.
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
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Options are the cache's settings, from [git.cache].
type Options struct {
	Dir     string        // the cache directory, on local disk
	MaxSize int64         // bytes of entries kept, 0 = no limit
	MaxAge  time.Duration // entries unused for longer are removed, 0 = no limit
	Git     string        // the git executable

	// Builder returns the command that runs Build for the entry at base and pack-objects' args: the hook itself.
	Builder func(base string, args []string) *exec.Cmd
}

const (
	packExt    = ".pack"
	tmpExt     = ".tmp"
	lockExt    = ".lock"
	readersExt = ".readers"
	pollWait   = 10 * time.Millisecond

	modeComplete  = 0o400 // the builder wrote the whole pack
	modeAbandoned = 0o200 // the build failed or stopped: never complete

	readerCheck   = 100 * time.Millisecond // how often a builder checks that someone still reads its pack
	evictInterval = time.Minute            // eviction after hits runs at most this often, and the server runs it this often

	noSpaceFile = "nospace"   // touched when a build could not write to the cache disk
	noSpaceWait = time.Minute // no build starts for this long after that
	minFreeDisk = 1 << 30     // no build starts with less free space on the cache disk, nor with less than MaxSize/10
	builderLog  = "builder.log"
	maxLogSize  = 1 << 20 // the builders' log is rotated once it is this large
)

var (
	// errBuildFailed means the build a request was reading failed after some of it was sent.
	errBuildFailed = errors.New("the shared pack build failed")
	// errAbandoned means the build failed; a request that sent nothing yet runs pack-objects itself.
	errAbandoned = errors.New("the shared pack build was abandoned")
	errNoSlot    = errors.New("no free build slot")
	errNoSpace   = errors.New("not enough space on the cache disk")
	errFull      = errors.New("the cache is full of builds in progress")
	errTooLarge  = errors.New("the pack would be larger than the cache")
)

// estimateSize is estimatePack; the tests replace it.
var estimateSize = estimatePack

// diskFree returns the free bytes of the file system that holds dir; the tests replace it.
var diskFree = freeSpace

// Serve runs pack-objects for the repository in repoDir: args are the hook's arguments (`git [options] pack-objects
// ...`). It answers from a complete entry, reads along with an identical build in progress, or starts the build and
// reads it. Without a repository ID, a builder or a free build slot it runs pack-objects without the cache.
func Serve(ctx context.Context, opts Options, repoID int64, repoDir string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if !isPackObjects(args) {
		return fmt.Errorf("not a pack-objects command: %q", args)
	}
	input, err := io.ReadAll(stdin)
	if err != nil {
		return err
	}
	run := func() error {
		cmd := exec.CommandContext(ctx, opts.Git, args[1:]...)
		cmd.Dir = repoDir
		cmd.Stdin = bytes.NewReader(input)
		cmd.Stdout = stdout
		cmd.Stderr = stderr
		return cmd.Run()
	}
	if repoID <= 0 || opts.Builder == nil {
		return run()
	}
	key, err := requestKey(ctx, opts.Git, repoDir, args, input)
	if err != nil {
		return run()
	}
	dir := filepath.Join(opts.Dir, strconv.FormatInt(repoID, 10))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return run()
	}
	e := entry{base: filepath.Join(dir, key), opts: opts}

	for {
		if served, err := e.serveComplete(stdout); served {
			count(opts.Dir, statHits)
			maybeEvict(opts)
			return err
		}
		// registered as a reader before a build can start, so the builder never sees an empty room
		readers, err := lockPath(e.base+readersExt, false, true, true)
		if err != nil {
			return run()
		}
		build, err := lockPath(e.base+lockExt, true, false, true)
		if err != nil {
			readers.Close()
			return run()
		}
		var f *os.File
		if build != nil {
			if served, err := e.serveComplete(stdout); served {
				build.Close()
				readers.Close()
				count(opts.Dir, statHits)
				return err
			}
			f, err = e.startBuild(build, repoDir, args, input) // the builder holds the lock now
			if err != nil {
				readers.Close()
				return run()
			}
			count(opts.Dir, statMisses)
		} else {
			f, err = os.Open(e.base + tmpExt)
			if errors.Is(err, fs.ErrNotExist) {
				readers.Close()
				time.Sleep(pollWait) // not created yet, or just completed
				continue
			} else if err != nil { // marked abandoned (unreadable), or worse
				readers.Close()
				return run()
			}
		}
		sent, err := follow(ctx, f, e.base+lockExt, stdout)
		f.Close()
		readers.Close()
		if err == nil {
			if build == nil {
				count(opts.Dir, statHits)
			}
			return nil
		}
		if errors.Is(err, errAbandoned) {
			if sent == 0 {
				return run()
			}
			return errBuildFailed
		}
		return err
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
	base string // <dir>/<repo ID>/<key>
	opts Options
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
	if e.opts.MaxAge > 0 && now.Sub(fi.ModTime()) > e.opts.MaxAge {
		_ = os.Remove(e.base + packExt)
		return false, nil
	}
	_ = os.Chtimes(e.base+packExt, now, now) // the modification time is the last use
	_, err = io.Copy(stdout, f)
	return true, err
}

// roomForBuild reports whether a build of about estimate bytes may start: the cache disk keeps max(1 GiB, MaxSize/10)
// free besides it and the builds in progress, and the entries and builds take at most MaxSize with it, after an
// eviction if needed. Otherwise the request runs without the cache, as it would without it, rather than failing when
// the disk fills mid-build. It runs under the admission lock, so builds starting at once count each other.
func roomForBuild(opts Options, estimate int64) error {
	if fi, err := os.Stat(filepath.Join(opts.Dir, noSpaceFile)); err == nil && time.Since(fi.ModTime()) < noSpaceWait {
		return errNoSpace
	}
	if opts.MaxSize > 0 && estimate > opts.MaxSize {
		return errTooLarge // it wouldn't be kept
	}
	usage := func() (used, unallocated int64) {
		entries, _ := listEntries(opts.Dir)
		for _, e := range entries {
			used += e.size
			if e.building {
				unallocated += max(0, e.size-e.allocated)
			}
		}
		return used, unallocated
	}
	used, unallocated := usage()
	tooFull := func() bool {
		free, ok := diskFree(opts.Dir)
		return ok && free-unallocated-estimate < max(minFreeDisk, opts.MaxSize/10)
	}
	if tooFull() {
		// the files of a builder that was killed take space until removed
		removeStale(opts.Dir, opts.Dir)
		if used, unallocated = usage(); tooFull() {
			return errNoSpace
		}
	}
	if opts.MaxSize <= 0 || used+estimate <= opts.MaxSize {
		return nil
	}
	evict(opts, estimate)
	if used, _ = usage(); used+estimate > opts.MaxSize {
		return errFull // what is left is builds in progress
	}
	return nil
}

// admit creates <key>.tmp for a build of about estimate bytes if roomForBuild allows it, under the node's admission
// lock. The estimate is recorded in <key>.lock, where listEntries reads it, and allocated on the file where the file
// system can, so the disk refuses it before any byte is sent.
func (e entry) admit(estimate int64) (*os.File, error) {
	admission, err := lockPath(filepath.Join(e.opts.Dir, "admit"+lockExt), true, true, true)
	if err != nil {
		return nil, err
	}
	defer admission.Close()
	if err := roomForBuild(e.opts, estimate); err != nil {
		return nil, err
	}
	_ = os.Chmod(e.base+lockExt, 0o600) // created under the umask
	if err := os.WriteFile(e.base+lockExt, []byte(strconv.FormatInt(estimate, 10)), 0o600); err != nil {
		return nil, err
	}
	tmp := e.base + tmpExt
	_ = os.Chmod(tmp, modeAbandoned) // left by a builder that crashed: its readers give up
	_ = os.Remove(tmp)
	w, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	err = w.Chmod(0o600) // the marks must not depend on the umask
	if err == nil {
		err = preallocate(w, estimate)
	}
	if err != nil {
		w.Close()
		_ = os.Remove(tmp)
		return nil, err
	}
	return w, nil
}

// startBuild starts the builder with the build lock (held by the caller), a build slot, the new <key>.tmp and the
// request's input, and returns <key>.tmp opened for reading.
func (e entry) startBuild(build *os.File, repoDir string, args []string, input []byte) (*os.File, error) {
	defer build.Close()
	slot := takeSlot(e.opts.Dir)
	if slot == nil {
		return nil, errNoSlot
	}
	defer slot.Close()
	w, err := e.admit(estimateSize(repoDir))
	if err != nil {
		return nil, err
	}
	defer w.Close()
	tmp := e.base + tmpExt
	r, err := os.Open(tmp)
	if err != nil {
		_ = os.Remove(tmp)
		return nil, err
	}
	// the input is a file, never a pipe that this process feeds: a builder must never read a cut request
	in, err := os.CreateTemp(e.opts.Dir, "input-")
	if err == nil {
		_ = os.Remove(in.Name())
		defer in.Close()
		if _, err = in.Write(input); err == nil {
			_, err = in.Seek(0, io.SeekStart)
		}
	}
	if err == nil {
		cmd := e.opts.Builder(e.base, args)
		cmd.Dir = repoDir
		cmd.Stdin = in
		cmd.ExtraFiles = []*os.File{w, build, slot} // fds 3, 4, 5 of the builder: BuildFile, and its locks
		// never the client's stderr: the builder outlives the request
		if log := openBuilderLog(e.opts.Dir); log != nil {
			defer log.Close()
			cmd.Stderr = log
		}
		detach(cmd)
		if err = cmd.Start(); err == nil {
			go func() { _ = cmd.Wait() }()
			return r, nil
		}
	}
	r.Close()
	_ = os.Remove(tmp)
	return nil, err
}

// openBuilderLog opens <dir>/builder.log for appending, after moving a large one to builder.log.1.
func openBuilderLog(dir string) *os.File {
	path := filepath.Join(dir, builderLog)
	if fi, err := os.Stat(path); err == nil && fi.Size() > maxLogSize {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil
	}
	return f
}

// follow sends the build in f as it grows, until the builder marks the file complete or abandoned, or its lock is
// released without either (it crashed).
func follow(ctx context.Context, f *os.File, lock string, stdout io.Writer) (int64, error) {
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
		state := fileMode(f)
		if state != modeComplete && state != modeAbandoned {
			// nobody holds the build lock (or a cleanup removed it): the builder is gone without marking the file
			if l, err := lockPath(lock, false, false, false); l != nil || errors.Is(err, fs.ErrNotExist) {
				if l != nil {
					l.Close()
				}
				if state = fileMode(f); state != modeComplete {
					state = modeAbandoned
				}
			}
		}
		switch state {
		case modeComplete: // the builder wrote all of it before marking it
			n, err := io.Copy(stdout, f)
			return sent + n, err
		case modeAbandoned:
			return sent, errAbandoned
		}
		select {
		case <-ctx.Done():
			return sent, ctx.Err()
		case <-time.After(pollWait):
		}
	}
}

func fileMode(f *os.File) os.FileMode {
	fi, err := f.Stat()
	if err != nil {
		return modeAbandoned
	}
	return fi.Mode().Perm()
}

// BuildFile is the builder's <key>.tmp, opened for writing by the process that started it.
func BuildFile() *os.File {
	return os.NewFile(3, "build")
}

// failWrite lets the tests fail the builder's writes to the cache disk.
var failWrite func(written int64) error

// Build is the builder: it runs pack-objects with args into out (BuildFile), in the current directory, and marks
// out complete or abandoned. It stops when nobody reads the pack any more.
func Build(ctx context.Context, opts Options, base string, args []string, stdin io.Reader, out *os.File) error {
	keepFromChildren(3, 4, 5) // the build file, the build lock and the slot stay with this process only
	abandon := func() {
		_ = out.Chmod(modeAbandoned)
		_ = out.Truncate(0) // readers keep the file open: free its space now, for the log on a full disk too
		_ = os.Remove(base + tmpExt)
		Evict(opts)
	}
	if !isPackObjects(args) {
		abandon()
		return fmt.Errorf("not a pack-objects command: %q", args)
	}
	cmd := exec.Command(opts.Git, args[1:]...)
	cmd.Stdin = stdin
	cmd.Stderr = os.Stderr // the builders' log
	ownGroup(cmd)
	// pack-objects is killed when the thread that started it ends (ownGroup's parent-death signal, on Linux), so the
	// thread stays this goroutine's until pack-objects was waited for
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		abandon()
		return err
	}
	if err := cmd.Start(); err != nil {
		abandon()
		return err
	}

	var (
		mu        sync.Mutex
		stopped   bool
		emptyRoom *os.File // the readers lock, held until the file is marked abandoned
	)
	stop := func() {
		mu.Lock()
		defer mu.Unlock()
		if !stopped {
			stopped = true
			killGroup(cmd)
		}
	}
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(readerCheck)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				stop()
				return
			case <-ticker.C:
				if l, _ := lockPath(base+readersExt, true, false, true); l != nil {
					mu.Lock()
					emptyRoom = l
					mu.Unlock()
					stop()
					return
				}
			}
		}
	}()

	var n int64
	buf := make([]byte, 256*1024)
	var copyErr error
	for {
		k, rerr := pipe.Read(buf)
		if k > 0 {
			if failWrite != nil {
				copyErr = failWrite(n)
			}
			if copyErr == nil {
				_, copyErr = out.Write(buf[:k])
			}
			n += int64(k)
			if copyErr != nil {
				touch(filepath.Join(opts.Dir, noSpaceFile)) // no build starts for a while: requests run uncached
				stop()
				break
			}
		}
		if rerr != nil {
			break
		}
	}
	waitErr := cmd.Wait()
	close(done)
	mu.Lock()
	defer mu.Unlock()
	if emptyRoom != nil {
		defer emptyRoom.Close()
	}
	if stopped || copyErr != nil || waitErr != nil {
		abandon()
		return errors.Join(errAbandoned, copyErr, waitErr)
	}
	if err := out.Truncate(n); err != nil { // frees what was allocated beyond the pack
		abandon()
		return err
	}
	if err := out.Sync(); err != nil {
		abandon()
		return err
	}
	if err := out.Chmod(modeComplete); err != nil {
		abandon()
		return err
	}
	if opts.MaxSize > 0 && n > opts.MaxSize {
		_ = os.Remove(base + tmpExt) // served to its readers, not kept
	} else if err := os.Rename(base+tmpExt, base+packExt); err != nil {
		_ = os.Remove(base + tmpExt)
	}
	Evict(opts)
	return nil
}

func touch(path string) {
	now := time.Now()
	if os.Chtimes(path, now, now) != nil {
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.Close()
		}
	}
}

// takeSlot takes one of the node's GOMAXPROCS build slots, or returns nil when all are taken.
func takeSlot(dir string) *os.File {
	for i := range runtime.GOMAXPROCS(0) {
		if l, _ := lockPath(filepath.Join(dir, "slot-"+strconv.Itoa(i)+lockExt), true, false, true); l != nil {
			return l
		}
	}
	return nil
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

// estimatePack is the size of the repository's objects, packed and loose: about what a full clone's pack takes, and
// more than any fetch's. It runs on misses only.
func estimatePack(repoDir string) int64 {
	var total int64
	objects := filepath.Join(repoDir, "objects")
	dirs, _ := os.ReadDir(objects)
	for _, d := range dirs {
		name := d.Name()
		if !d.IsDir() || name != "pack" && (len(name) != 2 || strings.Trim(name, "0123456789abcdef") != "") {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(objects, name))
		for _, f := range files {
			if name == "pack" && !strings.HasSuffix(f.Name(), ".pack") {
				continue
			}
			if fi, err := f.Info(); err == nil && fi.Mode().IsRegular() {
				total += fi.Size()
			}
		}
	}
	return total
}

type entryInfo struct {
	path      string
	size      int64 // a build counts as its estimate until it is larger
	allocated int64 // disk space the file takes
	used      time.Time
	building  bool // a .tmp: counted, never evicted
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
		building := strings.HasSuffix(path, tmpExt)
		if d.IsDir() || !building && !strings.HasSuffix(path, packExt) {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil // removed meanwhile
		}
		e := entryInfo{path: path, size: fi.Size(), allocated: allocated(fi), used: fi.ModTime(), building: building}
		if building {
			if b, err := os.ReadFile(strings.TrimSuffix(path, tmpExt) + lockExt); err == nil {
				estimate, _ := strconv.ParseInt(string(b), 10, 64)
				e.size = max(e.size, estimate)
			}
		}
		entries = append(entries, e)
		return nil
	})
	return entries, err
}

// maybeEvict runs Evict if it hasn't run for evictInterval.
func maybeEvict(opts Options) {
	if fi, err := os.Stat(filepath.Join(opts.Dir, "evict"+lockExt)); err == nil && time.Since(fi.ModTime()) < evictInterval {
		return
	}
	Evict(opts)
}

// RunEvictions runs Evict now and every evictInterval until ctx ends: the server's periodic cleanup.
func RunEvictions(ctx context.Context, opts Options) {
	ticker := time.NewTicker(evictInterval)
	defer ticker.Stop()
	for {
		Evict(opts)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Evict removes the entries unused for longer than MaxAge, then the least recently used ones until the entries and
// the builds in progress take at most MaxSize, and the files of builds that crashed. A request reading an entry
// keeps its open file.
func Evict(opts Options) {
	evict(opts, 0)
}

// evict is Evict leaving room for a build of reserve bytes.
func evict(opts Options, reserve int64) {
	path := filepath.Join(opts.Dir, "evict"+lockExt)
	lock, err := lockPath(path, true, false, true)
	if err != nil || lock == nil {
		return // another process is evicting
	}
	defer lock.Close()
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	removeStale(opts.Dir, opts.Dir)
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
		if e.building {
			continue
		}
		tooOld := opts.MaxAge > 0 && now.Sub(e.used) > opts.MaxAge
		if !tooOld && (opts.MaxSize <= 0 || total+reserve <= opts.MaxSize) {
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

// removeStale removes the temporary files and the locks of keys that no process builds or reads: a crash left the
// temporary files, the locks are left by every build. It only locks existing files.
func removeStale(root, dir string) {
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, lockExt) || filepath.Dir(path) == filepath.Clean(root) {
			return nil
		}
		base := strings.TrimSuffix(path, lockExt)
		build, err := lockPath(path, true, false, false)
		if err != nil || build == nil {
			return nil // a build is running
		}
		defer build.Close()
		readers, err := lockPath(base+readersExt, true, false, false)
		if err == nil && readers == nil || err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil // someone is reading, or about to build
		}
		if readers != nil {
			defer readers.Close()
			_ = os.Remove(base + readersExt)
		}
		_ = os.Chmod(base+tmpExt, modeAbandoned)
		_ = os.Remove(base + tmpExt)
		_ = os.Remove(path)
		return nil
	})
}

// Purge removes the complete entries of one repository (repoID > 0) or of all. Builds in progress are left alone:
// they are of the repository's current state. It only removes files, so any OS user may run it.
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
		if e.building {
			continue
		}
		if err := os.Remove(e.path); err == nil {
			removed++
		} else if !errors.Is(err, fs.ErrNotExist) {
			return removed, err
		}
	}
	return removed, nil
}

// PurgeRepo removes a repository's entries, its leftover files and, once empty, its directory: the repository was
// deleted or its directory moved, so no request will use them again.
func PurgeRepo(opts Options, repoID int64) error {
	if _, err := Purge(opts, repoID); err != nil {
		return err
	}
	dir := filepath.Join(opts.Dir, strconv.FormatInt(repoID, 10))
	removeStale(opts.Dir, dir)
	if entries, err := os.ReadDir(dir); err == nil && len(entries) == 0 {
		return os.Remove(dir)
	}
	return nil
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
		if !e.building {
			s.Bytes += e.size
			s.Entries++
		}
	}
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

// lockPath takes an exclusive or shared lock of path, waiting or not: nil, nil if it doesn't wait and another
// process holds a conflicting lock. Without create, a missing file is fs.ErrNotExist. A lock of a file that is no
// longer at path counts for nothing (removeStale unlinks lock files while holding them), so it locks again.
func lockPath(path string, exclusive, wait, create bool) (*os.File, error) {
	flags := os.O_RDONLY
	if create {
		flags |= os.O_CREATE
	}
	for {
		f, err := os.OpenFile(path, flags, 0o600)
		if err != nil {
			return nil, err
		}
		if err := lockFile(f, exclusive, wait); err != nil {
			f.Close()
			if errors.Is(err, errLocked) {
				return nil, nil //nolint:nilnil // nil, nil = held by another process
			}
			return nil, err
		}
		fi, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		now, err := os.Stat(path)
		if err == nil && os.SameFile(fi, now) {
			return f, nil
		}
		f.Close()
		if err != nil && (!create || !errors.Is(err, fs.ErrNotExist)) {
			return nil, err
		}
	}
}
