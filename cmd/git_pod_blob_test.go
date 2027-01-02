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
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/sas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const blobShare = "p-1"

// blobPods are Git pods of one share as in a cluster: processes of their own, each with its own disk, behind a front
// that speaks git's HTTP protocol and sends each request to the next pod that answers. The containers are in Azurite.
type blobPods struct {
	t       *testing.T
	pods    []*blobPod
	next    atomic.Int64
	only    atomic.Int64 // index+1 of the pod that takes every request, 0 for all
	front   *httptest.Server
	storage *httptest.Server // between the pods and Azurite
	hook    atomic.Pointer[storageHook]
	mainURL string
	prefix  string // of the containers' names, unique per test

	mu   sync.Mutex
	urls map[string]string
}

type blobPod struct {
	dir, addr string
	args      []string
	cmd       *exec.Cmd
	log       *os.File
}

func newBlobPods(t *testing.T, n int, args ...string) *blobPods {
	endpoint := os.Getenv("TEST_AZURITE_URL")
	if endpoint == "" {
		t.Skip("TEST_AZURITE_URL not set")
	}
	t.Cleanup(test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32)))
	b := &blobPods{t: t, urls: map[string]string{}, prefix: fmt.Sprintf("t%d-", time.Now().UnixNano())}
	// the main instance: allows every push
	mainInstance := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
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
		p := &blobPod{dir: t.TempDir(), addr: freeAddr(t), args: args}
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
	t.Cleanup(test.MockVariableValue(&gitpod.BlobContainer, func(_ context.Context, _, folder string) (string, error) {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.urls[folder], nil
	}))
	t.Cleanup(test.MockVariableValue(&gitpod.Address, func(string) string {
		i := int(b.next.Add(1)) % len(b.pods)
		if only := b.only.Load(); only > 0 {
			i = int(only - 1)
		}
		return "http://" + b.pods[i].addr
	}))
	b.front = httptest.NewServer(http.HandlerFunc(b.serve))
	t.Cleanup(b.front.Close)
	azurite := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: endpoint})
	b.storage = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := b.hook.Load(); h != nil && h.match(r) && b.hook.CompareAndSwap(h, nil) {
			if h.before != nil {
				h.before()
				panic(http.ErrAbortHandler) // the pod gets a dropped connection
			}
			w = &hookedWriter{ResponseWriter: w, h: h}
		}
		azurite.ServeHTTP(w, r)
	}))
	t.Cleanup(b.storage.Close)
	return b
}

// storageHook acts once at the first request to Azurite that matches: before sends nothing, after runs once Azurite
// answered, and the pod then gets a dropped connection, after cut bytes of the answer's body.
type storageHook struct {
	match         func(r *http.Request) bool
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
	key, err := gitpod.ShareKey(blobShare)
	require.NoError(b.t, err)
	p.cmd = exec.Command(os.Args[0], append([]string{"git-pod", "--share", blobShare, "--listen", p.addr, "--blob"}, p.args...)...)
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

func (p *blobPod) copies() string { return filepath.Join(p.dir, "shares", blobShare) }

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
	env := []string{"GITEA_REPO_ID=7", "GITEA_REPO_USER_NAME=org", "GITEA_REPO_NAME=repo", "GITEA_PUSHER_ID=1", "GITEA_PUSHER_NAME=a", "SSH_ORIGINAL_COMMAND=gitea-internal"}
	if v := r.Header.Get("Git-Protocol"); v != "" {
		env = append(env, "GIT_PROTOCOL="+v)
	}
	var out bytes.Buffer
	for range b.pods {
		out.Reset()
		if err = gitpod.Run(r.Context(), blobShare, folder, service, advertise, env, bytes.NewReader(in), &out); err == nil || !errors.Is(err, gitpod.ErrUnavailable) {
			break
		}
	}
	if err != nil && out.Len() == 0 { // git's own report of a refused push goes to the client, as from the main instance
		b.t.Logf("front: %s %s: %v", service, folder, err)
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
	cmd := exec.Command("git", append([]string{"-c", "protocol.version=2", "-c", "user.name=a", "-c", "user.email=a@example.com"}, args...)...)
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

// checkCopies checks that no pod's copy is damaged and no pod logged a container's SAS.
func (b *blobPods) checkCopies() {
	b.t.Helper()
	for _, p := range b.pods {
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
