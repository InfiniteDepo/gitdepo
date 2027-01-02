// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"forgejo.org/modules/gitblob"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/json"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blobShare is the share of tests that run no pods (newBlobPods gives each of its tests a share of its own).
const blobShare = "p-1"

var blobTokenKey = strings.Repeat("k", 32)

// blobEnv is git's environment for the repository in the tests' pods, as the main instance sends it.
var blobEnv = []string{"GITEA_REPO_ID=7", "GITEA_REPO_USER_NAME=org", "GITEA_REPO_NAME=repo", "GITEA_PUSHER_ID=1", "GITEA_PUSHER_NAME=a", "SSH_ORIGINAL_COMMAND=gitea-internal"}

// blobPods are Git pods of one share as in a cluster: processes of their own, each with its own disk, behind a front
// that speaks git's HTTP protocol and sends each request to the next pod that answers. The containers are in Azurite.
type blobPods struct {
	t       *testing.T
	share   string
	pods    []*blobPod
	next    atomic.Int64
	only    atomic.Int64 // index+1 of the pod that takes every request, 0 for all
	front   *httptest.Server
	storage *httptest.Server // between the pods and Azurite
	hook    atomic.Pointer[storageHook]
	refuse  atomic.Bool  // the main instance refuses every push
	packs   atomic.Int64 // pack uploads that reached the proxy
	mainURL string
	prefix  string // of the containers' names, unique per test

	mu   sync.Mutex
	urls map[string]string
}

type blobPod struct {
	share     string
	dir, addr string
	args      []string
	cmd       *exec.Cmd
	log       *os.File
}

// blobTests are the running tests' pods by share. What the main instance asks for a share goes to its test, so tests
// can run at the same time.
var blobTests struct {
	sync.Mutex
	last     int
	running  map[string]*blobPods
	restores []func()
}

// register gives b a share of its own until the test ends.
func (b *blobPods) register() {
	blobTests.Lock()
	defer blobTests.Unlock()
	if len(blobTests.running) == 0 {
		blobTests.running = map[string]*blobPods{}
		of := func(share string) *blobPods {
			blobTests.Lock()
			defer blobTests.Unlock()
			return blobTests.running[share]
		}
		blobTests.restores = []func(){
			test.MockVariableValue(&setting.GitPods.TokenKey, blobTokenKey),
			test.MockVariableValue(&gitpod.BlobContainer, func(_ context.Context, share, folder string) (string, error) {
				b := of(share)
				if b == nil {
					return "", errors.New("the test ended")
				}
				b.mu.Lock()
				defer b.mu.Unlock()
				return b.urls[folder], nil
			}),
			test.MockVariableValue(&gitpod.Address, func(share string) string {
				b := of(share)
				if b == nil {
					return "http://127.0.0.1:1"
				}
				i := int(b.next.Add(1)) % len(b.pods)
				if only := b.only.Load(); only > 0 {
					i = int(only - 1)
				}
				return "http://" + b.pods[i].addr
			}),
		}
	}
	blobTests.last++
	b.share = fmt.Sprintf("p-%d", blobTests.last)
	blobTests.running[b.share] = b
	b.t.Cleanup(func() {
		blobTests.Lock()
		defer blobTests.Unlock()
		delete(blobTests.running, b.share)
		if len(blobTests.running) == 0 {
			for _, restore := range blobTests.restores {
				restore()
			}
		}
	})
}

func newBlobPods(t *testing.T, n int, args ...string) *blobPods {
	endpoint := os.Getenv("TEST_AZURITE_URL")
	if endpoint == "" {
		t.Skip("TEST_AZURITE_URL not set")
	}
	b := &blobPods{t: t, urls: map[string]string{}, prefix: fmt.Sprintf("t%d-", time.Now().UnixNano())}
	b.register()
	b.prefix += b.share + "-"
	// the main instance: allows every push, unless refuse is set
	mainInstance := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.Contains(r.URL.Path, "/hook/pre-receive/") && b.refuse.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"err":"refused","user_msg":"refused by the test"}`))
			return
		}
		if strings.Contains(r.URL.Path, "/hook/pre-receive/") {
			_, _ = w.Write([]byte("ok"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(mainInstance.Close)
	b.mainURL = mainInstance.URL
	for range n {
		p := &blobPod{share: b.share, dir: t.TempDir(), addr: freeAddr(t), args: args}
		b.pods = append(b.pods, p)
		b.start(p)
	}
	t.Cleanup(func() {
		for i, p := range b.pods {
			p.kill()
			assert.Empty(t, p.processes(), "pod %d is gone with every process it started", i+1)
			if t.Failed() {
				t.Logf("pod %d:\n%s", i+1, p.logs())
			}
		}
	})
	b.front = httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.front.Close)
	azurite := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: endpoint})
	b.storage = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if packUpload(r) {
			b.packs.Add(1)
		}
		if h := b.hook.Load(); h != nil && h.match(r) && b.hook.CompareAndSwap(h, nil) {
			if h.wait != nil {
				h.wait()
			}
			switch {
			case h.status != 0:
				http.Error(w, "refused by the test", h.status)
				return
			case h.before != nil:
				h.before()
				panic(http.ErrAbortHandler) // the pod gets a dropped connection
			case h.wait != nil:
				azurite.ServeHTTP(w, r)
				return
			}
			w = &hookedWriter{ResponseWriter: w, h: h}
		}
		azurite.ServeHTTP(w, r)
	}))
	t.Cleanup(b.storage.Close)
	return b
}

// storageHook acts once at the first request to Azurite that matches: wait runs first, then status answers it with
// that status, or before runs and the pod gets a dropped connection; else a request with wait goes on unchanged, and
// one without: after runs once Azurite answered, and the pod then gets a dropped connection, after cut bytes of the
// answer's body.
type storageHook struct {
	match         func(r *http.Request) bool
	status        int
	wait          func()
	before, after func()
	cut           int
}

type hookedWriter struct {
	http.ResponseWriter
	h       *storageHook
	written int
}

func (w *hookedWriter) WriteHeader(code int) {
	if w.h.after != nil {
		w.h.after()
	}
	if w.h.cut == 0 {
		panic(http.ErrAbortHandler)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *hookedWriter) Write(p []byte) (int, error) {
	if left := w.h.cut - w.written; len(p) >= left {
		_, _ = w.ResponseWriter.Write(p[:left])
		w.ResponseWriter.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	w.written += len(p)
	return w.ResponseWriter.Write(p)
}

func uploadOf(suffix string) func(r *http.Request) bool {
	return func(r *http.Request) bool { return r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, suffix) }
}

func packUpload(r *http.Request) bool {
	return r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/packs/pack-") && strings.HasSuffix(r.URL.Path, ".pack")
}

func packDownload(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/packs/pack-") && strings.HasSuffix(r.URL.Path, ".pack")
}

func freeAddr(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().String()
}

// start runs the pod's process on its own disk, and waits until it is ready.
func (b *blobPods) start(p *blobPod) {
	require.Empty(b.t, p.processes(), "nothing of the pod's earlier run is left")
	var err error
	p.log, err = os.OpenFile(filepath.Join(p.dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(b.t, err)
	key, err := gitpod.ShareKey(b.share)
	require.NoError(b.t, err)
	p.cmd = exec.Command(os.Args[0], append([]string{"git-pod", "--share", b.share, "--listen", p.addr, "--blob"}, p.args...)...)
	p.cmd.Stdout, p.cmd.Stderr = p.log, p.log
	p.cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + p.dir, "TMPDIR=" + p.dir, testAppEnv + "=1", p.marker(),
		"GITEA_I_AM_BEING_UNSAFE_RUNNING_AS_ROOT=true", "GITEA_WORK_DIR=" + p.dir,
		"GITEA__SECURITY__INSTALL_LOCK=true",
		"GITEA__SERVER__INTERNAL_LISTENER_PATH=" + filepath.Join(p.dir, "run", "i.sock"),
		"GITEA__REPOSITORY__ROOT=" + filepath.Join(p.dir, "repos"),
		"GITEA__REPOSITORY__STORAGE_SHARES_ROOT=" + filepath.Join(p.dir, "shares"),
		"GITEA__GIT_PODS__MAIN_URL=" + b.mainURL + "/",
		gitpod.ShareKeyEnv + "=" + key,
	}
	require.NoError(b.t, p.cmd.Start())
	require.Eventually(b.t, func() bool {
		resp, err := http.Get("http://" + p.addr + "/healthz")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 30*time.Second, 50*time.Millisecond, "the pod starts: %s", p.logs())
	require.Contains(b.t, p.processes(), p.cmd.Process.Pid, "kill finds the pod's processes")
}

func (p *blobPod) logs() string {
	content, _ := os.ReadFile(filepath.Join(p.dir, "log"))
	return string(content)
}

// kill is a pod that is gone at once with every process it started, as when its node fails. git runs in process
// groups of its own (modules/process), so they are found by a variable that only this pod's processes inherit.
func (p *blobPod) kill() {
	_ = p.cmd.Process.Kill()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		pids := p.processes()
		if len(pids) == 0 {
			break
		}
		for _, pid := range pids {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
	_ = p.cmd.Wait()
	_ = p.log.Close()
}

func (p *blobPod) marker() string { return "GITDEPO_TEST_BLOB_POD=" + p.dir }

// processes are the pod's processes that still run (a killed one that isn't reaped yet has no environment).
func (p *blobPod) processes() (pids []int) {
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		env, err := os.ReadFile(filepath.Join("/proc", e.Name(), "environ"))
		if err == nil && slices.Contains(strings.Split(string(env), "\x00"), p.marker()) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func (p *blobPod) copies() string { return filepath.Join(p.dir, "shares", p.share) }

// repo creates an empty repository with a container of its own, and returns its clone URL.
func (b *blobPods) repo(folder string) string {
	// Azurite's well-known development key
	key := "Eby8vdM02xNOcqFlqUwJPLlmEtlCDXJ1OUzFT50uSRZ6IFsuFq2UVErCz4I6tq/" + "K1SZFPTOtr/KBHBeksoGMGw=="
	cred, err := container.NewSharedKeyCredential("devstoreaccount1", key)
	require.NoError(b.t, err)
	c, err := container.NewClientWithSharedKeyCredential("http://"+os.Getenv("TEST_AZURITE_URL")+"/devstoreaccount1/"+b.prefix+gitblob.ContainerName(folder), cred, nil)
	require.NoError(b.t, err)
	_, err = c.Create(b.t.Context(), nil)
	require.NoError(b.t, err)
	containerURL, err := c.GetSASURL(sas.ContainerPermissions{Read: true, Create: true, Write: true}, time.Now().Add(time.Hour), nil)
	require.NoError(b.t, err)
	require.NoError(b.t, gitblob.Create(b.t.Context(), containerURL, "refs/heads/main"))
	require.Error(b.t, gitblob.Create(b.t.Context(), containerURL, "refs/heads/main"), "never over an existing repository")
	containerURL = b.storage.URL + strings.TrimPrefix(containerURL, "http://"+os.Getenv("TEST_AZURITE_URL")) // the pods go through the proxy
	b.mu.Lock()
	b.urls[folder] = containerURL
	b.mu.Unlock()
	return b.front.URL + "/" + folder
}

func (b *blobPods) serve(w http.ResponseWriter, r *http.Request) {
	folder, op, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	advertise := op == "info/refs"
	service := strings.TrimPrefix(op, "git-")
	if advertise {
		service = strings.TrimPrefix(r.URL.Query().Get("service"), "git-")
	}
	body := io.Reader(r.Body)
	if r.Header.Get("Content-Encoding") == "gzip" {
		var err error
		if body, err = gzip.NewReader(r.Body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	in, err := io.ReadAll(body)
	if err != nil {
		return
	}
	env := blobEnv
	if v := r.Header.Get("Git-Protocol"); v != "" {
		env = append(slices.Clone(env), "GIT_PROTOCOL="+v)
	}
	var out bytes.Buffer
	for range b.pods {
		out.Reset()
		// another pod only for a request that no pod took; a push is never sent again, as by the main instance
		if err = gitpod.Run(r.Context(), b.share, folder, service, advertise, env, bytes.NewReader(in), &out); !errors.Is(err, gitpod.ErrUnavailable) || service == "receive-pack" && !advertise {
			break
		}
	}
	if err != nil && out.Len() == 0 { // git's own report of a refused push goes to the client, as from the main instance
		b.t.Logf("front: %s %s: %v", service, folder, err)
		if errors.Is(err, gitpod.ErrUnavailable) {
			http.Error(w, gitpod.UnavailableMessage, http.StatusServiceUnavailable)
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	kind := "result"
	if advertise {
		kind = "advertisement"
	}
	w.Header().Set("Content-Type", fmt.Sprintf("application/x-git-%s-%s", service, kind))
	if advertise {
		line := "# service=git-" + service + "\n"
		fmt.Fprintf(w, "%04x%s0000", len(line)+4, line)
	}
	_, _ = w.Write(out.Bytes())
}

func tryGit(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute) // a client left waiting fails the test
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "protocol.version=2", "-c", "protocol.ext.allow=always", "-c", "user.name=a", "-c", "user.email=a@example.com"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := tryGit(dir, args...)
	require.NoError(t, err, "git %v: %s", args, out)
	return out
}

func commitFile(t *testing.T, dir, name, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	runGit(t, dir, "add", name)
	runGit(t, dir, "commit", "-q", "-m", name)
}

func (b *blobPods) clone(remote string) string {
	b.t.Helper()
	dir := filepath.Join(b.t.TempDir(), "w")
	runGit(b.t, "", "clone", "-q", remote, dir)
	return dir
}

// checkCopies checks that no pod's copy is damaged or keeps a push's temporary files, and no pod logged a container's
// SAS.
func (b *blobPods) checkCopies() {
	b.t.Helper()
	for _, p := range b.pods {
		assert.Eventually(b.t, func() bool { // a request ends just after its answer
			tmp, _ := filepath.Glob(filepath.Join(p.copies(), "*.git", "blob-push-*"))
			return len(tmp) == 0
		}, 10*time.Second, 20*time.Millisecond)
		dirs, err := filepath.Glob(filepath.Join(p.copies(), "*.git"))
		require.NoError(b.t, err)
		for _, dir := range dirs {
			runGit(b.t, dir, "fsck", "--connectivity-only")
		}
		assert.NotContains(b.t, p.logs(), "sig=")
	}
}

func TestBlobPods(t *testing.T) {
	b := newBlobPods(t, 2)
	remote := b.repo("7.git")

	// written through one pod, read through the other, which has no copy
	b.only.Store(1)
	w := b.clone(remote)
	commitFile(t, w, "README.md", "hello")
	runGit(t, w, "push", "-q", "origin", "HEAD:main", "HEAD:refs/tags/v1")
	b.only.Store(2)
	w2 := b.clone(remote)
	assert.Equal(t, runGit(t, w, "rev-parse", "HEAD"), runGit(t, w2, "rev-parse", "HEAD", "v1^{commit}")[:40])

	// the second pod moves the branch, deletes the tag, and makes a ref below the tag's old name
	commitFile(t, w2, "two", "2")
	runGit(t, w2, "push", "-q", "origin", "HEAD:main", ":refs/tags/v1")
	runGit(t, w2, "push", "-q", "origin", "HEAD:refs/tags/v1/rc1")
	b.only.Store(1)
	assert.Equal(t, runGit(t, w2, "rev-parse", "HEAD")+"\trefs/heads/main", runGit(t, "", "ls-remote", remote, "main"))
	assert.Equal(t, runGit(t, w2, "rev-parse", "HEAD")+"\trefs/tags/v1/rc1", runGit(t, "", "ls-remote", "--tags", remote))

	// a push on top of the old commit loses, a forced one with the right lease wins
	commitFile(t, w, "three", "3")
	_, err := tryGit(w, "push", "-q", "origin", "HEAD:main")
	require.Error(t, err)
	runGit(t, w, "push", "-q", "--force-with-lease=main:"+runGit(t, w2, "rev-parse", "HEAD"), "origin", "HEAD:main")
	b.only.Store(2)
	runGit(t, w2, "fetch", "-q", "origin", "main")
	assert.Equal(t, runGit(t, w, "rev-parse", "HEAD"), runGit(t, w2, "rev-parse", "origin/main"))
	b.checkCopies()
}

// agent commits and pushes to main, and fetches, rebases and pushes again as long as others are faster.
func agent(dir string, i, rounds int, stored, retries *atomic.Int64) error {
	for round := range rounds {
		name := fmt.Sprintf("agent%d-%d", i, round)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o600); err != nil {
			return err
		}
		for _, args := range [][]string{{"add", name}, {"commit", "-q", "-m", name}} {
			if out, err := tryGit(dir, args...); err != nil {
				return fmt.Errorf("git %v: %s", args, out)
			}
		}
		for try := 0; ; try++ {
			out, err := tryGit(dir, "push", "-q", "origin", "HEAD:main")
			if err == nil {
				stored.Add(1)
				break
			}
			if try == 200 {
				return fmt.Errorf("never stored: %s", out)
			}
			retries.Add(1)
			_, _ = tryGit(dir, "pull", "-q", "--rebase", "origin", "main")
		}
	}
	return nil
}

// Agents push to the same branch through two pods at once: one wins each time, the others fetch, rebase and push
// again, and no commit that a push reported as stored is lost. With a killed pod in the middle too.
func TestBlobPodsConcurrentPushes(t *testing.T) {
	t.Parallel()
	const agents, rounds = 8, 3
	b := newBlobPods(t, 2)
	remote := b.repo("7.git")
	seed := b.clone(remote)
	commitFile(t, seed, "README.md", "hello")
	runGit(t, seed, "push", "-q", "origin", "HEAD:main")

	var stored, retries atomic.Int64
	var wg sync.WaitGroup
	defer wg.Wait() // also when the test stops early: an agent's assert must not outlive it
	for i := range agents {
		dir := b.clone(remote)
		wg.Go(func() { assert.NoError(t, agent(dir, i, rounds, &stored, &retries)) })
	}
	require.Eventually(t, func() bool { return stored.Load() >= agents }, time.Minute, 5*time.Millisecond)
	b.pods[0].kill()
	time.Sleep(300 * time.Millisecond) // the other pod has all the pushes
	b.start(b.pods[0])
	wg.Wait()

	for i := range b.pods {
		b.only.Store(int64(i + 1))
		w := b.clone(remote)
		runGit(t, w, "fsck", "--full")
		assert.Equal(t, fmt.Sprint(1+agents*rounds), runGit(t, w, "rev-list", "--count", "HEAD"))
		for a := range agents {
			for round := range rounds {
				assert.FileExists(t, filepath.Join(w, fmt.Sprintf("agent%d-%d", a, round)))
			}
		}
	}
	b.checkCopies()
	t.Logf("%d pushes stored, %d tries lost to another push or the killed pod", stored.Load(), retries.Load())
}

// A pod's copies stay within its cache size: the ones unused for longest go, and come back when they are used again.
func TestBlobPodsCacheSize(t *testing.T) {
	const size = 1 << 20
	b := newBlobPods(t, 1, "--blob-cache-size", "3MiB")
	copies := func() (names []string) {
		dirs, err := filepath.Glob(filepath.Join(b.pods[0].copies(), "*.git"))
		require.NoError(t, err)
		for _, dir := range dirs {
			names = append(names, filepath.Base(dir))
		}
		return names
	}
	var remotes []string
	heads := map[string]string{}
	for i := range 4 {
		remote := b.repo(fmt.Sprintf("%d.git", i+1))
		remotes = append(remotes, remote)
		w := b.clone(remote)
		commitFile(t, w, "data", randomText(size))
		runGit(t, w, "push", "-q", "origin", "HEAD:main")
		heads[remote] = runGit(t, w, "rev-parse", "HEAD")
	}
	require.Less(t, len(copies()), 4, "some made room")
	assert.NotContains(t, copies(), "1.git", "the one unused for longest")
	assert.Contains(t, copies(), "4.git")
	for _, remote := range append(remotes, remotes...) {
		assert.Equal(t, heads[remote], runGit(t, b.clone(remote), "rev-parse", "HEAD"))
	}

	// larger than the cache: refused, and the pod goes on
	big := b.repo("9.git")
	w := b.clone(big)
	commitFile(t, w, "data", randomText(6*size))
	runGit(t, w, "push", "-q", "origin", "HEAD:main")
	assert.NotContains(t, copies(), "9.git")
	_, err := tryGit("", "clone", "-q", big, filepath.Join(t.TempDir(), "big"))
	require.Error(t, err)
	assert.Contains(t, b.pods[0].logs(), gitblob.ErrCacheFull.Error())
	assert.Equal(t, heads[remotes[0]], runGit(t, b.clone(remotes[0]), "rev-parse", "HEAD"))
}

// randomText doesn't compress to less than n bytes.
func randomText(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return string(buf)
}

// A directory with other files, such as a mounted share, is never emptied.
func TestPrepareBlobShareRefusesOtherFiles(t *testing.T) {
	defer test.MockVariableValue(&setting.RepoStorage.SharesRoot, t.TempDir())()
	repo := filepath.Join(setting.RepoStorage.SharesRoot, blobShare, "7.git")
	require.NoError(t, os.MkdirAll(repo, 0o700))
	require.ErrorContains(t, prepareBlobShare(blobShare), "aren't a cache")
	assert.DirExists(t, repo)
}

// A pod killed at each step of storing a push: before its pack is uploaded, after the upload but before the state is
// replaced, and after that but before the client got its answer. Each time the other pod serves the repository with
// every push the client was told about, and pushing again works, through both pods.
func TestBlobPodsKilledDuringPush(t *testing.T) {
	for _, tc := range []struct {
		name   string
		hook   func(kill func()) *storageHook
		stored bool
	}{
		{"before the pack is uploaded", func(kill func()) *storageHook { return &storageHook{match: packUpload, before: kill} }, false},
		{"before the state is replaced", func(kill func()) *storageHook {
			return &storageHook{match: uploadOf("/state.json"), before: kill}
		}, false},
		{"before the client is answered", func(kill func()) *storageHook {
			return &storageHook{match: uploadOf("/state.json"), after: kill}
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newBlobPods(t, 2)
			remote := b.repo("7.git")
			b.only.Store(1)
			w := b.clone(remote)
			commitFile(t, w, "README.md", "hello")
			runGit(t, w, "push", "-q", "origin", "HEAD:main")
			told := runGit(t, w, "rev-parse", "HEAD")

			commitFile(t, w, "two", "2")
			b.hook.Store(tc.hook(b.pods[0].kill))
			out, err := tryGit(w, "push", "-q", "origin", "HEAD:main")
			require.Error(t, err, "the client is never told about a push its pod didn't answer: %s", out)
			require.Nil(t, b.hook.Load(), "the pod was killed at that step")

			b.only.Store(2)
			w2 := b.clone(remote)
			runGit(t, w2, "fsck", "--full")
			if tc.stored {
				assert.Equal(t, runGit(t, w, "rev-parse", "HEAD"), runGit(t, w2, "rev-parse", "HEAD"), "stored, although the client saw an error")
			} else {
				assert.Equal(t, told, runGit(t, w2, "rev-parse", "HEAD"))
			}

			runGit(t, w, "push", "-q", "origin", "HEAD:main")
			commitFile(t, w, "three", "3")
			runGit(t, w, "push", "-q", "origin", "HEAD:main")
			b.start(b.pods[0])
			b.only.Store(1)
			commitFile(t, w, "four", "4")
			runGit(t, w, "push", "-q", "origin", "HEAD:main")
			for i := range b.pods {
				b.only.Store(int64(i + 1))
				clone := b.clone(remote)
				runGit(t, clone, "fsck", "--full")
				assert.Equal(t, runGit(t, w, "rev-parse", "HEAD"), runGit(t, clone, "rev-parse", "HEAD"))
				assert.Equal(t, "4", runGit(t, clone, "rev-list", "--count", "HEAD"))
			}
			b.checkCopies()
		})
	}
}

// A download cut off in the middle of a pack leaves no damaged copy, and a push whose upload or whose answer to the
// new state is cut off is stored once the SDK sent it again.
func TestBlobPodsCutOff(t *testing.T) {
	b := newBlobPods(t, 2)
	remote := b.repo("7.git")
	b.only.Store(1)
	w := b.clone(remote)
	commitFile(t, w, "data", randomText(256<<10))

	b.hook.Store(&storageHook{match: packUpload})
	runGit(t, w, "push", "-q", "origin", "HEAD:main")
	require.Nil(t, b.hook.Load())
	commitFile(t, w, "two", "2")
	b.hook.Store(&storageHook{match: uploadOf("/state.json")})
	runGit(t, w, "push", "-q", "origin", "HEAD:main")
	require.Nil(t, b.hook.Load())

	b.only.Store(2)
	b.hook.Store(&storageHook{match: packDownload, cut: 100 << 10})
	_, _ = tryGit("", "clone", "-q", remote, filepath.Join(t.TempDir(), "cut")) // may fail: the front tries only twice
	require.Nil(t, b.hook.Load())
	w2 := b.clone(remote)
	runGit(t, w2, "fsck", "--full")
	assert.Equal(t, runGit(t, w, "rev-parse", "HEAD"), runGit(t, w2, "rev-parse", "HEAD"))
	b.checkCopies()
}

// A pod's copy removed from outside, in the middle of the pod's work, is made again at the next request.
func TestBlobPodsCopyRemoved(t *testing.T) {
	b := newBlobPods(t, 1)
	remote := b.repo("7.git")
	w := b.clone(remote)
	commitFile(t, w, "README.md", "hello")
	runGit(t, w, "push", "-q", "origin", "HEAD:main")
	require.NoError(t, os.RemoveAll(filepath.Join(b.pods[0].copies(), "7.git")))
	w2 := b.clone(remote)
	assert.Equal(t, runGit(t, w, "rev-parse", "HEAD"), runGit(t, w2, "rev-parse", "HEAD"))
	commitFile(t, w2, "two", "2")
	runGit(t, w2, "push", "-q", "origin", "HEAD:main")
	runGit(t, w, "pull", "-q", "origin", "main")
	runGit(t, w, "fsck", "--full")
	b.checkCopies()
}

// A push's objects are uploaded before git locks its branch: while pod 1's upload is held back, pod 2 moves the
// branch and pod 1 serves a clone at once, with pod 2's push. Pod 1's push then loses, and goes in after a rebase.
func TestBlobPodsUploadBeforeLock(t *testing.T) {
	b := newBlobPods(t, 2)
	remote := b.repo("7.git")
	b.only.Store(1)
	w := b.clone(remote)
	commitFile(t, w, "README.md", "hello")
	runGit(t, w, "push", "-q", "origin", "HEAD:main")
	w2 := b.clone(remote)

	held, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	b.hook.Store(&storageHook{match: packUpload, wait: func() { close(held); <-release }})
	commitFile(t, w, "one", "1")
	pushed := make(chan string, 1)
	go func() {
		out, err := tryGit(w, "push", "-q", "origin", "HEAD:main")
		pushed <- fmt.Sprintf("%v: %s", err, out)
	}()
	select {
	case <-held:
	case <-time.After(time.Minute):
		t.Fatal("pod 1 never uploaded the push's pack")
	}
	heldAt := time.Now()

	b.only.Store(2)
	commitFile(t, w2, "two", "2")
	runGit(t, w2, "push", "-q", "origin", "HEAD:main")
	b.only.Store(1)
	start := time.Now()
	clone := b.clone(remote)
	assert.Less(t, time.Since(start), 5*time.Second, "the clone waits for no lock")
	assert.Equal(t, runGit(t, w2, "rev-parse", "HEAD"), runGit(t, clone, "rev-parse", "HEAD"))

	time.Sleep(time.Until(heldAt.Add(6 * time.Second))) // past git's receive.keepAlive: the answer has begun
	releaseOnce()
	var result string
	select {
	case result = <-pushed:
		assert.NotContains(t, result, "<nil>", "the push lost to pod 2's")
	case <-time.After(2 * time.Minute):
		t.Fatal("pod 1's push never ended")
	}
	// the clone moved the branch in pod 1's copy: some versions of git see that before they run the hook
	if !strings.Contains(result, "cannot lock ref") {
		assert.Contains(t, b.pods[0].logs(), gitblob.ErrRefMoved.Error())
	}
	runGit(t, w, "pull", "-q", "--rebase", "origin", "main")
	runGit(t, w, "push", "-q", "origin", "HEAD:main")
	for i := range b.pods {
		b.only.Store(int64(i + 1))
		clone := b.clone(remote)
		runGit(t, clone, "fsck", "--full")
		assert.Equal(t, runGit(t, w, "rev-parse", "HEAD"), runGit(t, clone, "rev-parse", "HEAD"))
		assert.Equal(t, "3", runGit(t, clone, "rev-list", "--count", "HEAD"))
	}
	b.checkCopies()
}

// A push that takes longer than git's receive.keepAlive (5 s) to store, so that git's keepalives began its answer,
// ends soon after it fails, over HTTP and SSH: it lost to another pod's push, its upload or the storage failed, or
// its pod was killed. It is never reported as stored, and goes in when pushed again (after a rebase, if it lost).
func TestBlobPodsSlowPushFails(t *testing.T) {
	interrupted := "the push was interrupted and may not be stored: fetch, then push again"
	type variant struct{ transport, protocol, quiet string }
	for _, tc := range []struct {
		name     string
		hook     func(b *blobPods, hold func()) *storageHook
		lost     bool              // pod 2 moves the branch meanwhile
		want     map[string]string // what the client is told, by transport
		variants []variant
	}{
		{
			name: "lost to another push",
			hook: func(_ *blobPods, hold func()) *storageHook { return &storageHook{match: packUpload, wait: hold} },
			lost: true,
			want: map[string]string{"http": gitblob.ErrRefMoved.Error(), "ssh": gitblob.ErrRefMoved.Error()},
			variants: []variant{
				{"http", "2", "-q"},
				{"http", "2", "-v"},
				{"http", "0", "-q"},
				{"http", "0", "-v"},
				{"ssh", "2", "-q"},
				{"ssh", "0", "-v"},
			},
		},
		{
			name: "upload failed",
			hook: func(_ *blobPods, hold func()) *storageHook {
				return &storageHook{match: packUpload, wait: hold, status: http.StatusForbidden}
			},
			want:     map[string]string{"http": "The push could not be stored, try again", "ssh": "The push could not be stored, try again"},
			variants: []variant{{"http", "2", "-q"}, {"ssh", "0", "-v"}},
		},
		{
			name: "storage failed",
			hook: func(b *blobPods, hold func()) *storageHook {
				return &storageHook{match: packUpload, wait: func() {
					hold()
					b.hook.Store(&storageHook{match: func(r *http.Request) bool {
						return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/state.json")
					}, status: http.StatusForbidden}) // the SDK sends a 500 again
				}}
			},
			want:     map[string]string{"http": interrupted, "ssh": "The push could not be stored, try again"},
			variants: []variant{{"http", "2", "-q"}, {"ssh", "0", "-v"}},
		},
		{
			name: "pod killed",
			hook: func(b *blobPods, hold func()) *storageHook {
				return &storageHook{match: packUpload, wait: hold, before: b.pods[0].kill}
			},
			// the pod's answer hadn't begun (it holds git's few bytes back): the main instance answers as for a pod
			// that can't be reached
			want:     map[string]string{"http": "503", "ssh": "Internal Server Connection Error"},
			variants: []variant{{"http", "2", "-q"}, {"ssh", "0", "-v"}},
		},
	} {
		for _, v := range tc.variants {
			t.Run(fmt.Sprintf("%s/%s protocol %s %s", tc.name, v.transport, v.protocol, v.quiet), func(t *testing.T) {
				t.Parallel()
				b := newBlobPods(t, 2)
				remote := b.repo("7.git")
				b.only.Store(1)
				w := b.clone(remote)
				commitFile(t, w, "README.md", "hello")
				runGit(t, w, "push", "-q", "origin", "HEAD:main")
				told := runGit(t, w, "rev-parse", "HEAD")
				w2 := b.clone(remote)
				if v.transport == "ssh" {
					runGit(t, w, "remote", "set-url", "origin", b.sshRemote(0, "7.git"))
				}

				held, release := make(chan struct{}), make(chan struct{})
				releaseOnce := sync.OnceFunc(func() { close(release) })
				defer releaseOnce()
				b.hook.Store(tc.hook(b, func() { close(held); <-release }))
				commitFile(t, w, "one", "1")
				type result struct {
					out string
					err error
					at  time.Time
				}
				pushed := make(chan result, 1)
				go func() {
					out, err := tryGit(w, "-c", "protocol.version="+v.protocol, "push", v.quiet, "origin", "HEAD:main")
					pushed <- result{out, err, time.Now()}
				}()
				select {
				case <-held:
				case <-time.After(time.Minute):
					t.Fatal("pod 1 never uploaded the push's pack")
				}
				heldAt := time.Now()
				b.only.Store(2) // no clone from pod 1 meanwhile: git would see the moved branch and refuse by itself
				if tc.lost {
					commitFile(t, w2, "two", "2")
					runGit(t, w2, "push", "-q", "origin", "HEAD:main")
					told = runGit(t, w2, "rev-parse", "HEAD")
				}
				time.Sleep(time.Until(heldAt.Add(8 * time.Second))) // past git's receive.keepAlive: the answer has begun
				releasedAt := time.Now()
				releaseOnce()
				var r result
				select {
				case r = <-pushed:
				case <-time.After(3 * time.Minute):
					t.Fatal("pod 1's push never ended")
				}
				require.Error(t, r.err, r.out)
				assert.Less(t, r.at.Sub(releasedAt), 5*time.Second, "the client ends soon after the failure")
				assert.Contains(t, r.out, tc.want[v.transport], "the client is told why")
				assert.NotContains(t, r.out, strings.TrimPrefix(b.storage.URL, "http://"))
				assert.NotContains(t, r.out, "sig=")
				assert.NotContains(t, r.out, b.pods[0].dir)
				if tc.lost && v.transport == "http" { // over SSH, git's stderr goes to the client
					assert.Contains(t, b.pods[0].logs(), gitblob.ErrRefMoved.Error())
				}
				require.Nil(t, b.hook.Load(), "the hook acted")

				w3 := b.clone(remote)
				assert.Equal(t, told, runGit(t, w3, "rev-parse", "HEAD"), "not stored")
				if b.pods[0].cmd.ProcessState != nil {
					b.start(b.pods[0])
				}
				b.only.Store(1)
				if tc.lost {
					runGit(t, w, "pull", "-q", "--rebase", "origin", "main")
				}
				runGit(t, w, "push", "-q", "origin", "HEAD:main")
				count := "2"
				if tc.lost {
					count = "3"
				}
				for i := range b.pods {
					b.only.Store(int64(i + 1))
					clone := b.clone(remote)
					runGit(t, clone, "fsck", "--full")
					assert.Equal(t, runGit(t, w, "rev-parse", "HEAD"), runGit(t, clone, "rev-parse", "HEAD"))
					assert.Equal(t, count, runGit(t, clone, "rev-list", "--count", "HEAD"))
				}
				b.checkCopies()
			})
		}
	}
}

// blobSSHEnv makes the test binary run a git service in a Git pod as serv does over SSH (ServGitPod): sshRemote's
// `ext::` remotes run it.
const blobSSHEnv = "GITDEPO_TEST_BLOB_SSH"

// sshRemote is a remote that reaches the repository in folder through pod i as over SSH.
func (b *blobPods) sshRemote(i int, folder string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	// in a file: git shows the remote, and the client must see no address of the pods or the storage
	file := filepath.Join(b.t.TempDir(), "ssh")
	require.NoError(b.t, os.WriteFile(file, []byte(b.pods[i].addr+"\n"+folder+"\n"+b.urls[folder]+"\n"+b.share), 0o600))
	return fmt.Sprintf("ext::env %s=%s %s %%S", blobSSHEnv, file, os.Args[0])
}

// blobSSH runs the git service args[1] in the pod, on the folder and container of sshRemote's file, on the process's
// stdin and stdout, writes the end of git's stderr, and returns git's exit code, as serv does.
func blobSSH(args []string) int {
	data, err := os.ReadFile(os.Getenv(blobSSHEnv))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	remote := strings.SplitN(string(data), "\n", 4)
	setting.GitPods.TokenKey = blobTokenKey
	gitpod.Address = func(string) string { return "http://" + remote[0] }
	gitpod.BlobContainer = func(context.Context, string, string) (string, error) { return remote[2], nil }
	env := blobEnv
	if v := os.Getenv("GIT_PROTOCOL"); v != "" {
		env = append(slices.Clone(env), "GIT_PROTOCOL="+v)
	}
	session, err := gitpod.StartSSH(context.Background(), remote[3], remote[1], strings.TrimPrefix(args[1], "git-"), env, os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	exit, stderr, err := session.Wait(os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, "Internal Server Connection Error")
		return 1
	}
	fmt.Fprint(os.Stderr, stderr)
	return exit
}

// A push that the main instance refuses uploads nothing; one whose upload fails is refused and changes no ref. Both
// go in when pushed again.
func TestBlobPodsRefusedPush(t *testing.T) {
	b := newBlobPods(t, 1)
	remote := b.repo("7.git")
	w := b.clone(remote)
	commitFile(t, w, "README.md", "hello")
	runGit(t, w, "push", "-q", "origin", "HEAD:main")
	told := runGit(t, w, "rev-parse", "HEAD")
	commitFile(t, w, "two", "2")
	uploads := b.packs.Load()

	b.refuse.Store(true)
	out, err := tryGit(w, "push", "origin", "HEAD:main")
	require.Error(t, err)
	assert.Contains(t, out, "refused by the test")
	assert.Equal(t, uploads, b.packs.Load(), "no pack of a refused push")
	b.refuse.Store(false)

	b.hook.Store(&storageHook{match: packUpload, status: http.StatusForbidden})
	out, err = tryGit(w, "push", "origin", "HEAD:main")
	require.Error(t, err)
	assert.Contains(t, out, "The push could not be stored, try again")
	require.Nil(t, b.hook.Load())
	assert.Equal(t, told+"\trefs/heads/main", runGit(t, "", "ls-remote", remote, "main"))
	assert.Equal(t, told, runGit(t, filepath.Join(b.pods[0].copies(), "7.git"), "rev-parse", "main"), "the pod's copy too")

	uploads = b.packs.Load()
	runGit(t, w, "push", "-q", "origin", "HEAD:main")
	assert.Equal(t, uploads+1, b.packs.Load(), "one pack per push")
	// git may change the refs of one push one by one: they share the pack
	commitFile(t, w, "three", "3")
	runGit(t, w, "branch", "other", "HEAD~1")
	runGit(t, w, "push", "-q", "origin", "HEAD:main", "HEAD:refs/heads/three", "other")
	assert.Equal(t, uploads+2, b.packs.Load(), "one pack for all refs of a push")
	assert.NotContains(t, b.pods[0].logs(), "keep the pushed pack")
	assert.Equal(t, runGit(t, w, "rev-parse", "HEAD"), runGit(t, b.clone(remote), "rev-parse", "HEAD"))
	b.checkCopies()
}

// storePush opens the copy of the repository in folder in a store of the test's own process, as a pod does for a
// push, and returns the push's ID.
func storePush(t *testing.T, b *blobPods, s *gitblob.Store, dir, folder string) (string, func()) {
	b.mu.Lock()
	containerURL := b.urls[folder]
	b.mu.Unlock()
	env, done, err := s.Open(t.Context(), dir, containerURL)
	require.NoError(t, err)
	return strings.TrimPrefix(env, private.EnvBlobPush+"="), done
}

// callStore calls a handler of the store for a push, as the pod's socket does.
func callStore(h http.HandlerFunc, push string, body any) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(data))
	r.SetPathValue("push", push)
	rec := httptest.NewRecorder()
	h(rec, r)
	return rec
}

// A commit with a ref update that pre-receive didn't see (as from proc-receive) makes and uploads its own pack.
func TestBlobPodsPrepareNotCovering(t *testing.T) {
	b := newBlobPods(t, 1)
	b.repo("7.git")
	w := filepath.Join(t.TempDir(), "w")
	runGit(t, "", "init", "-q", "-b", "main", w)
	commitFile(t, w, "README.md", "hello")
	runGit(t, w, "switch", "-q", "-c", "other")
	commitFile(t, w, "two", "2")
	a, o := runGit(t, w, "rev-parse", "main"), runGit(t, w, "rev-parse", "other")

	s := gitblob.NewStore(1 << 30)
	dir := filepath.Join(t.TempDir(), "7.git")
	push, done := storePush(t, b, s, dir, "7.git")
	runGit(t, dir, "fetch", "-q", w, "main", "other") // the objects, as git has them at the commit
	zero := strings.Repeat("0", 40)
	uploads := b.packs.Load()
	rec := callStore(s.ServePrepare, push, private.HookBlobPrepareOptions{Updates: []string{zero + " " + a + " refs/heads/main"}})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = callStore(s.ServeHook, push, []string{zero + " " + a + " refs/heads/main", zero + " " + o + " refs/heads/other"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, uploads+2, b.packs.Load(), "the prepared pack, and one for the commit")
	done()
	tmp, _ := filepath.Glob(filepath.Join(dir, "blob-push-*"))
	assert.Empty(t, tmp)

	// a copy made from the state has everything
	dir2 := filepath.Join(t.TempDir(), "7.git")
	_, done = storePush(t, b, s, dir2, "7.git")
	defer done()
	runGit(t, dir2, "fsck", "--full")
	assert.Equal(t, a+"\n"+o, runGit(t, dir2, "rev-parse", "main", "other"))
}

// The pod takes only a quarantine directory directly inside the push's copy, also after resolving symlinks.
func TestBlobPodsPrepareQuarantine(t *testing.T) {
	b := newBlobPods(t, 1)
	b.repo("7.git")
	s := gitblob.NewStore(1 << 30)
	dir := filepath.Join(t.TempDir(), "7.git")
	push, done := storePush(t, b, s, dir, "7.git")
	defer done()
	outside := filepath.Join(t.TempDir(), "tmp_objdir-incoming-x")
	require.NoError(t, os.Mkdir(outside, 0o700))
	link := filepath.Join(dir, "objects", "tmp_objdir-incoming-link")
	require.NoError(t, os.Symlink(outside, link))
	inside := filepath.Join(dir, "objects", "tmp_objdir-incoming-ok")
	require.NoError(t, os.Mkdir(inside, 0o700))
	for path, code := range map[string]int{
		outside:                           http.StatusConflict,
		link:                              http.StatusConflict,
		filepath.Join(dir, "objects"):     http.StatusConflict,
		filepath.Join(inside, "..", ".."): http.StatusConflict,
		inside:                            http.StatusOK,
	} {
		rec := callStore(s.ServePrepare, push, private.HookBlobPrepareOptions{Quarantine: path})
		assert.Equal(t, code, rec.Code, "%s: %s", path, rec.Body.String())
	}
}
