// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package gitblob keeps git repositories in Azure Blob Storage, one container per repository, for Git pods without a
// shared volume (docs/git-blob-storage.md). A container holds immutable packs and one state blob: the refs, and the
// packs that hold everything they reach. A pod serves git from a disposable copy on its own disk: Open brings the copy
// up to the state before each request, and a push takes effect when Commit replaces the state blob on the condition
// that nobody else did (its ETag), whichever pod it runs on.
package gitblob

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	"forgejo.org/modules/private"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"golang.org/x/sync/errgroup"
)

const (
	stateBlob = "state.json"
	packDir   = "packs/"
	// commitAttempts bounds how often a push tries again because another push to the repository was faster
	commitAttempts = 50
)

// setRefsTimeout is how long a request waits for a push that holds the lock of a ref which another pod changed.
const setRefsTimeout = 10 * time.Second

var (
	errSetRefs   = errors.New("update the refs of the pod's copy")
	errUnchanged = errors.New("unchanged")
)

var (
	packPattern = regexp.MustCompile(`^pack-([0-9a-f]{40}|[0-9a-f]{64})$`)
	oidPattern  = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// ErrCacheFull is a repository that doesn't fit in the pod's cache next to the ones in use.
var ErrCacheFull = errors.New("no room in the pod's repository cache")

// ErrRefMoved is a push that lost to another one of the same ref.
var ErrRefMoved = errors.New("the branch or tag was changed by another push: fetch first, then push again")

// state is the content of a repository's state blob.
type state struct {
	Head  string            `json:"head"`
	Refs  map[string]string `json:"refs"`
	Packs []pack            `json:"packs"`
}

type pack struct {
	Name string `json:"name"`
	Size int64  `json:"size"` // of the pack and its index
}

// ContainerName is the container of the repository in folder (<repository ID>.git, or <repository ID>.wiki.git), in
// the storage account of its organization. It holds the ID, so renames and moves between projects change nothing.
func ContainerName(folder string) string {
	return "repo-" + strings.ReplaceAll(strings.TrimSuffix(folder, ".git"), ".", "-")
}

// open takes the container's URL with a SAS that allows reading, creating and writing blobs in this container only.
func open(containerURL string) (*container.Client, error) {
	c, err := container.NewClientWithNoCredential(containerURL, nil)
	return c, clean(err)
}

// clean drops the URL a transport error quotes (its query is the SAS), and the address and body a storage error
// quotes.
func clean(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return fmt.Errorf("blob storage: %s: %w", urlErr.Op, urlErr.Err)
	}
	if respErr, ok := errors.AsType[*azcore.ResponseError](err); ok {
		return storageError{respErr}
	}
	return err
}

// storageError is a storage error that says only its status and code; bloberror.HasCode still finds it.
type storageError struct{ err *azcore.ResponseError }

func (e storageError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("blob storage: status %d %s", e.err.StatusCode, e.err.ErrorCode))
}

func (e storageError) Unwrap() error { return e.err }

// Create makes the container an empty repository; one that is a repository already is an error.
func Create(ctx context.Context, containerURL, head string) error {
	c, err := open(containerURL)
	if err != nil {
		return err
	}
	return save(ctx, c, &state{Head: head, Refs: map[string]string{}}, &blob.ModifiedAccessConditions{IfNoneMatch: new(azcore.ETagAny)})
}

func save(ctx context.Context, c *container.Client, s *state, cond *blob.ModifiedAccessConditions) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = c.NewBlockBlobClient(stateBlob).UploadBuffer(ctx, b, &blockblob.UploadBufferOptions{
		AccessConditions: &blob.AccessConditions{ModifiedAccessConditions: cond},
	})
	return clean(err)
}

// load reads the state and its ETag, or fails with errUnchanged when it still has the ETag known.
func load(ctx context.Context, c *container.Client, known azcore.ETag) (*state, azcore.ETag, error) {
	opts := &blob.DownloadStreamOptions{}
	if known != "" {
		opts.AccessConditions = &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfNoneMatch: &known}}
	}
	var raw *http.Response
	res, err := c.NewBlobClient(stateBlob).DownloadStream(policy.WithCaptureResponse(ctx, &raw), opts)
	if err != nil {
		return nil, "", clean(err)
	}
	defer res.Body.Close()
	if raw.StatusCode == http.StatusNotModified { // no error for the SDK
		return nil, "", errUnchanged
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, "", clean(err)
	}
	var s state
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, "", fmt.Errorf("repository state: %w", err)
	}
	if s.Refs == nil {
		s.Refs = map[string]string{}
	}
	return &s, *res.ETag, nil
}

// Store is a pod's copies of the repositories it served since it started, and the pushes running on them. The copies
// take at most maxSize bytes: the least recently used ones that no request uses make room for others.
type Store struct {
	maxSize int64

	mu     sync.Mutex
	copies map[string]*localCopy
	pushes map[string]*push
}

// localCopy is a repository's copy on the pod's disk. Its lock orders the reads of the state that change the copy
// with the pushes' commits, so an older state is never applied over a newer one.
type localCopy struct {
	sync.Mutex
	etag azcore.ETag // of the state the copy was last brought up to

	// under the store's lock
	users    int
	lastUsed time.Time
	size     int64
}

type push struct {
	dir string
	l   *localCopy
	c   *container.Client

	prepared *prepared // under the store's lock
}

// prepared is a push's pack, uploaded by the pre-receive hook before git locks any ref (ServePrepare).
type prepared struct {
	tmp    string          // holds the pack until commit moves it into the copy
	added  pack            // without a name if the push brings no objects
	covers map[string]bool // the new object IDs of the updates it was made for
}

// NewStore returns a store without copies.
func NewStore(maxSize int64) *Store {
	return &Store{maxSize: maxSize, copies: map[string]*localCopy{}, pushes: map[string]*push{}}
}

// Open brings the copy at dir up to the repository's current state, makes it when the pod has none, and keeps it until
// done. git receive-pack on the copy needs the variable env: with it, the pre-receive hook uploads the push's objects
// (ServePrepare) and the reference-transaction hook commits the push to the container (ServeHook).
func (s *Store) Open(ctx context.Context, dir, containerURL string) (env string, done func(), err error) {
	c, err := open(containerURL)
	if err != nil {
		return "", nil, err
	}
	s.mu.Lock()
	l := s.copies[dir]
	if l == nil {
		l = &localCopy{}
		s.copies[dir] = l
	}
	l.users++
	id := rand.Text()
	s.pushes[id] = &push{dir: dir, l: l, c: c}
	s.mu.Unlock()
	done = func() {
		size := diskUsage(filepath.Join(dir, "objects"))
		s.mu.Lock()
		defer s.mu.Unlock()
		if pre := s.pushes[id].prepared; pre != nil { // a push that ends in any way
			_ = os.RemoveAll(pre.tmp)
		}
		delete(s.pushes, id)
		l.users--
		l.lastUsed = time.Now()
		if l.users == 0 { // else a download may be running, which has its own reservation
			l.size = size
		}
		s.makeRoom(0) // for what a push added
	}
	// a push of this pod can hold the lock of a ref to update while it waits for the copy's lock: let it go on
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if err = s.sync(ctx, l, dir, c); !errors.Is(err, errSetRefs) || ctx.Err() != nil || time.Since(start) > setRefsTimeout {
			break
		}
	}
	if err != nil {
		done()
		return "", nil, err
	}
	return private.EnvBlobPush + "=" + id, done, nil
}

func diskUsage(dir string) (size int64) {
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // a temporary file that is gone
		}
		if info, err := d.Info(); err == nil && !d.IsDir() {
			size += info.Size()
		}
		return nil
	})
	return size
}

// makeRoom removes the least recently used copies without users until need more bytes fit, and reports whether they
// do. The caller holds the store's lock.
func (s *Store) makeRoom(need int64) bool {
	for {
		used, oldest := need, ""
		for dir, l := range s.copies {
			used += l.size
			if l.users == 0 && (oldest == "" || l.lastUsed.Before(s.copies[oldest].lastUsed)) {
				oldest = dir
			}
		}
		if used <= s.maxSize {
			return true
		}
		if oldest == "" {
			return false
		}
		// a request that needs it again finds no copy, and makes one
		if err := os.RemoveAll(oldest); err != nil {
			log.Error("Git blob storage: remove the unused copy %s: %v", oldest, err)
		}
		delete(s.copies, oldest)
	}
}

func (s *Store) reserve(l *localCopy, need int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.makeRoom(need) {
		return ErrCacheFull
	}
	l.size += need
	return nil
}

// copyConfig is added to a copy's git config: a push stays one pack, nothing repacks the copy, and a ref update waits
// for the lock of a push that is just ending.
const copyConfig = `[receive]
	unpackLimit = 1
	autogc = false
[gc]
	auto = 0
[maintenance]
	auto = false
[core]
	filesRefLockTimeout = 2000
`

func (s *Store) sync(ctx context.Context, l *localCopy, dir string, c *container.Client) error {
	l.Lock()
	defer l.Unlock()
	if _, err := os.Stat(filepath.Join(dir, "objects", "pack")); l.etag != "" && err != nil { // removed from outside
		l.etag = ""
	}
	st, etag, err := load(ctx, c, l.etag)
	if errors.Is(err, errUnchanged) {
		return nil
	} else if err != nil {
		return err
	}
	if !strings.HasPrefix(st.Head, git.BranchPrefix) {
		return fmt.Errorf("repository state: invalid head %q", st.Head)
	}
	if l.etag == "" {
		if err := os.RemoveAll(dir); err != nil { // what an earlier try left
			return err
		}
		s.mu.Lock()
		l.size = 0 // the downloads reserve it again
		s.mu.Unlock()
		if err := git.InitRepository(ctx, dir, true, objectFormat(st)); err != nil {
			return err
		}
		f, err := os.OpenFile(filepath.Join(dir, "config"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		_, err = f.WriteString(copyConfig)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
	}
	if err := s.fetchPacks(ctx, l, c, dir, st.Packs); err != nil {
		return err
	}
	if err := setRefs(ctx, dir, st); err != nil {
		return err
	}
	l.etag = etag
	return nil
}

func objectFormat(st *state) string {
	for _, oid := range st.Refs {
		if len(oid) == 64 {
			return git.Sha256ObjectFormat.Name()
		}
	}
	return git.Sha1ObjectFormat.Name()
}

func (s *Store) fetchPacks(ctx context.Context, l *localCopy, c *container.Client, dir string, packs []pack) error {
	local := filepath.Join(dir, "objects", "pack")
	var missing []string
	var need int64
	for _, p := range packs {
		if !packPattern.MatchString(p.Name) {
			return fmt.Errorf("repository state: invalid pack %q", p.Name)
		}
		if _, err := os.Stat(filepath.Join(local, p.Name+".idx")); err != nil {
			missing = append(missing, p.Name)
			need += p.Size
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if err := s.reserve(l, need); err != nil {
		return err
	}
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(8)
	for _, name := range missing {
		g.Go(func() error {
			for _, ext := range []string{".pack", ".idx"} { // git reads a pack once it has its index
				if err := download(ctx, c, name+ext, filepath.Join(local, name+ext)); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil { // the caller tries again, and reserves again
		s.mu.Lock()
		l.size -= need
		s.mu.Unlock()
		return err
	}
	return nil
}

func download(ctx context.Context, c *container.Client, name, file string) error {
	tmp, err := os.CreateTemp(filepath.Dir(file), "tmp_blob_")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := c.NewBlobClient(packDir+name).DownloadFile(ctx, tmp, nil); err != nil {
		return fmt.Errorf("download %s: %w", name, clean(err))
	}
	return os.Rename(tmp.Name(), file)
}

// localRefs are the refs of the copy: each was read from the state, or committed by a push of this pod.
func localRefs(ctx context.Context, dir string) (map[string]string, error) {
	out, _, err := git.NewCommand(ctx, "for-each-ref", "--format=%(objectname) %(refname)").RunStdString(&git.RunOpts{Dir: dir})
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for line := range strings.Lines(out) {
		oid, ref, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		refs[ref] = oid
	}
	return refs, nil
}

func setRefs(ctx context.Context, dir string, st *state) error {
	// not the request's: a killed update-ref leaves its lock files, and every later request of the copy fails on them
	ctx = context.WithoutCancel(ctx)
	have, err := localRefs(ctx, dir)
	if err != nil {
		return err
	}
	var deletes, updates bytes.Buffer
	for ref := range have {
		if st.Refs[ref] == "" {
			fmt.Fprintf(&deletes, "delete %s\x00\x00", ref)
		}
	}
	for ref, oid := range st.Refs {
		if have[ref] != oid {
			fmt.Fprintf(&updates, "update %s\x00%s\x00\x00", ref, oid)
		}
	}
	// the deletes first: "a" must be gone before "a/b" can be made
	for _, in := range []*bytes.Buffer{&deletes, &updates} {
		if in.Len() == 0 {
			continue
		}
		if _, _, err := git.NewCommand(ctx, "-c", "core.filesRefLockTimeout=0", "-c", "core.packedRefsTimeout=0", "update-ref", "--no-deref", "-z", "--stdin").RunStdString(&git.RunOpts{Dir: dir, Stdin: in}); err != nil {
			return fmt.Errorf("%w: %w", errSetRefs, err)
		}
	}
	// only when it changed: a push to the default branch holds HEAD's lock too
	if head, err := os.ReadFile(filepath.Join(dir, "HEAD")); err == nil && string(head) == "ref: "+st.Head+"\n" {
		return nil
	}
	if err := git.NewCommand(ctx, "symbolic-ref", "HEAD").AddDynamicArguments(st.Head).Run(&git.RunOpts{Dir: dir}); err != nil {
		return fmt.Errorf("%w: %w", errSetRefs, err)
	}
	return nil
}

// ServeHook takes the reference-transaction hook's call on the pod's own socket (private.HookBlobCommit): git has the
// push's objects and holds the locks of its refs, and updates them only if the answer is 200.
func (s *Store) ServeHook(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	p := s.pushes[r.PathValue("push")]
	s.mu.Unlock()
	var lines []string
	err := errors.New("unknown push")
	if p != nil {
		if err = json.NewDecoder(r.Body).Decode(&lines); err == nil {
			err = s.commit(r.Context(), p, lines)
		}
	}
	answer(w, err)
}

// ServePrepare takes the pre-receive hook's call on the pod's own socket (private.HookBlobPrepare): the main instance
// accepted the push, whose objects are still in git's quarantine, and git locks no ref before the answer is 200.
func (s *Store) ServePrepare(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("push")
	s.mu.Lock()
	p := s.pushes[id]
	s.mu.Unlock()
	var opts private.HookBlobPrepareOptions
	err := errors.New("unknown push")
	if p != nil {
		if err = json.NewDecoder(r.Body).Decode(&opts); err == nil {
			err = s.prepare(r.Context(), id, p, opts)
		}
	}
	answer(w, err)
}

func answer(w http.ResponseWriter, err error) {
	resp := private.Response{}
	if err != nil {
		resp.Err, resp.UserMsg = err.Error(), "The push could not be stored, try again"
		if errors.Is(err, ErrRefMoved) {
			resp.UserMsg = err.Error()
		} else {
			log.Error("Git blob storage: push: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

type refUpdate struct{ old, new, ref string } // "" for a ref that doesn't exist

func parseUpdates(lines []string) ([]refUpdate, error) {
	var updates []refUpdate
	for _, line := range lines {
		f := strings.SplitN(line, " ", 3)
		if len(f) != 3 || !oidPattern.MatchString(f[0]) || !oidPattern.MatchString(f[1]) {
			return nil, fmt.Errorf("unsupported ref update %q", line)
		}
		if !strings.HasPrefix(f[2], "refs/") {
			continue // HEAD, along with the branch it names
		}
		for i := range f[:2] {
			if strings.Trim(f[i], "0") == "" {
				f[i] = ""
			}
		}
		updates = append(updates, refUpdate{f[0], f[1], f[2]})
	}
	return updates, nil
}

// quarantineDir is the quarantine directory that git made for the push in the copy at dir, the hook sends its path.
func quarantineDir(dir, path string) (string, error) {
	objects, err := filepath.EvalSymlinks(filepath.Join(dir, "objects"))
	if err != nil {
		return "", err
	}
	q, err := filepath.EvalSymlinks(path)
	if err != nil || filepath.Dir(q) != objects || !strings.HasPrefix(filepath.Base(q), "tmp_objdir-incoming-") {
		return "", fmt.Errorf("invalid quarantine directory %q", path)
	}
	return q, nil
}

func (s *Store) prepare(ctx context.Context, id string, p *push, opts private.HookBlobPrepareOptions) error {
	updates, err := parseUpdates(opts.Updates)
	if err != nil {
		return err
	}
	var env []string
	if opts.Quarantine != "" { // none for a push without objects
		q, err := quarantineDir(p.dir, opts.Quarantine)
		if err != nil {
			return err
		}
		env = append(os.Environ(), private.GitObjectDirectory+"="+q, private.GitAlternativeObjectDirectories+"="+filepath.Join(p.dir, "objects"))
	}
	pre := &prepared{covers: map[string]bool{}}
	for _, u := range updates {
		if u.new != "" {
			pre.covers[u.new] = true
		}
	}
	if pre.tmp, err = os.MkdirTemp(p.dir, "blob-push-"); err != nil {
		return err
	}
	pre.added, err = uploadPack(ctx, p, pre.tmp, updates, env)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil && s.pushes[id] != p {
		err = errors.New("the push ended")
	}
	if err != nil {
		_ = os.RemoveAll(pre.tmp)
		return err
	}
	if p.prepared != nil {
		_ = os.RemoveAll(p.prepared.tmp)
	}
	p.prepared = pre
	return nil
}

func (s *Store) commit(ctx context.Context, p *push, lines []string) error {
	updates, err := parseUpdates(lines)
	if err != nil || len(updates) == 0 {
		return err
	}
	s.mu.Lock()
	pre := p.prepared
	s.mu.Unlock()
	var tmp string
	var added pack
	// what pre-receive didn't see (proc-receive, say) is made and uploaded now
	if pre != nil && !slices.ContainsFunc(updates, func(u refUpdate) bool { return u.new != "" && !pre.covers[u.new] }) {
		tmp, added = pre.tmp, pre.added
	} else {
		if tmp, err = os.MkdirTemp(p.dir, "blob-push-"); err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if added, err = uploadPack(ctx, p, tmp, updates, nil); err != nil {
			return err
		}
	}
	p.l.Lock()
	defer p.l.Unlock()
	for attempt := range commitAttempts {
		if werr := wait(ctx, attempt); werr != nil {
			return errors.Join(werr, err)
		}
		st, etag, lerr := load(ctx, p.c, "")
		if lerr != nil {
			return errors.Join(lerr, err)
		}
		// an earlier try whose answer got lost, or that the SDK sent twice, took effect
		if attempt > 0 && !slices.ContainsFunc(updates, func(u refUpdate) bool { return st.Refs[u.ref] != u.new }) {
			return nil
		}
		for _, u := range updates {
			if st.Refs[u.ref] != u.old {
				return ErrRefMoved
			}
			if u.new == "" {
				delete(st.Refs, u.ref)
			} else {
				st.Refs[u.ref] = u.new
			}
		}
		if added.Name != "" && !slices.Contains(st.Packs, added) {
			st.Packs = append(st.Packs, added)
		}
		if err = save(ctx, p.c, st, &blob.ModifiedAccessConditions{IfMatch: &etag}); err == nil {
			if added.Name != "" { // the next sync would download it otherwise
				for _, ext := range []string{".pack", ".idx"} {
					if err := os.Rename(filepath.Join(tmp, added.Name+ext), filepath.Join(p.dir, "objects", "pack", added.Name+ext)); err != nil {
						log.Warn("Git blob storage: keep the pushed pack: %v", err)
						break
					}
				}
				if pre != nil && tmp == pre.tmp { // git may change a push's refs one by one: the next ones find it in the copy
					pre.added = pack{}
				}
			}
			return nil
		}
		if !bloberror.HasCode(err, bloberror.ConditionNotMet) {
			log.Warn("Git blob storage: store the state, try %d: %v", attempt+1, err)
		}
	}
	return fmt.Errorf("the repository is too busy: %w", err)
}

// wait is the pause before another try of a state change.
func wait(ctx context.Context, attempt int) error {
	if attempt == 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Duration(min(attempt, 10)) * 10 * time.Millisecond):
		return nil
	}
}

// ValidBranch reports whether name can be the default branch: a branch name git allows that is no option, no path
// and no other ref (HEAD, refs/...). The branch need not exist.
func ValidBranch(name string) bool {
	return name != "" && !strings.HasPrefix(name, "-") && !git.IsReservedRefName(name) && git.IsValidRefPattern(name)
}

// SetHead makes branch the repository's default branch (HEAD). It replaces only the head of the state, on the
// condition that nobody changed the state meanwhile, as a push does (commit), so a push and this never undo each
// other. Once it returns nil, the change is stored; each pod's copy follows at its next request (sync).
func SetHead(ctx context.Context, containerURL, branch string) error {
	if !ValidBranch(branch) {
		return fmt.Errorf("invalid branch name %q", branch)
	}
	c, err := open(containerURL)
	if err != nil {
		return err
	}
	head := git.BranchPrefix + branch
	for attempt := range commitAttempts {
		if werr := wait(ctx, attempt); werr != nil {
			return errors.Join(werr, err)
		}
		st, etag, lerr := load(ctx, c, "")
		if lerr != nil {
			return errors.Join(lerr, err)
		}
		if st.Head == head { // also an earlier try whose answer got lost, or that the SDK sent twice
			return nil
		}
		st.Head = head
		if err = save(ctx, c, st, &blob.ModifiedAccessConditions{IfMatch: &etag}); err == nil {
			return nil
		}
		if !bloberror.HasCode(err, bloberror.ConditionNotMet) {
			log.Warn("Git blob storage: store the default branch, try %d: %v", attempt+1, err)
		}
	}
	return fmt.Errorf("the repository is too busy: %w", err)
}

// uploadPack uploads one pack of the objects the updates bring, made in tmp, and returns it (without a name if they bring none). What
// the copy's refs reach is left out: those refs were in the state, and no pack is ever taken out of it.
// env is git's, with the quarantine of a push that pre-receive checks (nil: the pod's).
func uploadPack(ctx context.Context, p *push, tmp string, updates []refUpdate, env []string) (added pack, err error) {
	have, err := localRefs(ctx, p.dir)
	if err != nil {
		return added, err
	}
	var revs strings.Builder
	brings := false
	for _, u := range updates {
		if u.new != "" {
			brings = true
			revs.WriteString(u.new + "\n")
		}
	}
	if !brings {
		return added, nil
	}
	seen := map[string]bool{}
	for _, oid := range have {
		if !seen[oid] {
			seen[oid] = true
			revs.WriteString("^" + oid + "\n")
		}
	}
	out, _, err := git.NewCommand(ctx, "pack-objects", "--revs", "--non-empty", "--delta-base-offset", "-q").
		AddDynamicArguments(filepath.Join(tmp, "pack")).
		RunStdString(&git.RunOpts{Dir: p.dir, Env: env, Stdin: strings.NewReader(revs.String()), UseContextTimeout: true})
	if err != nil {
		return added, err
	}
	hash := strings.TrimSpace(out)
	if hash == "" {
		return added, nil
	}
	name := "pack-" + hash
	added = pack{Name: name, Size: diskUsage(tmp)}
	g, ctx := errgroup.WithContext(ctx)
	for _, ext := range []string{".pack", ".idx"} {
		g.Go(func() error {
			f, err := os.Open(filepath.Join(tmp, name+ext))
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err = p.c.NewBlockBlobClient(packDir+name+ext).UploadFile(ctx, f, nil); err != nil {
				return fmt.Errorf("upload %s: %w", name+ext, clean(err))
			}
			return nil
		})
	}
	return added, g.Wait()
}
