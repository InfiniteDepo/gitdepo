// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/indexer/code/bleve"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/indexer/code/zoekt"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// contentServer serves the content API of the instances and points the pods (this process) at it; it records the
// actions asked.
func contentServer(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var actions []string
	h := ContentHandler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		actions = append(actions, strings.TrimPrefix(r.URL.Path, contentPrefix))
		mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(test.MockVariableValue(&setting.Indexer.RepoContentURL, srv.URL))
	t.Cleanup(func() { internal.RemoteMaxFileSize.Store(0) })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(actions)
	}
}

func removeFiles(t *testing.T, repoID int64, names ...string) {
	t.Helper()
	repo, err := repo_model.GetRepositoryByID(t.Context(), repoID)
	require.NoError(t, err)
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	run("clone", "-q", "-b", repo.DefaultBranch, repo.RepoPath(), ".")
	run(append([]string{"rm", "-q"}, names...)...)
	run("commit", "-q", "-m", "remove")
	run("push", "-q", "origin", "HEAD:"+repo.DefaultBranch)
}

func searchFiles(t *testing.T, idx internal.Indexer, repoID int64, keyword string) []string {
	t.Helper()
	_, res, _, err := idx.Search(t.Context(), &internal.SearchOptions{
		RepoIDs: []int64{repoID}, Keyword: keyword, Mode: SearchModeExact, Paginator: &db.ListOptions{Page: 1, PageSize: 50},
	})
	require.NoError(t, err)
	var names []string
	for _, r := range res {
		names = append(names, r.Filename+": "+strings.TrimSpace(r.Content))
	}
	slices.Sort(names)
	return names
}

// A pod indexes a repository through the instances' content API (head, tree, blobs) and finds what an index
// built from the repository volume finds, after a first index and after a change with a removal.
func TestIndexThroughContentAPI(t *testing.T) {
	unittest.PrepareTestEnv(t)
	const repoID = 1
	pushFiles(t, repoID, "", map[string]string{"a.txt": "contentmarker alpha", "b.txt": "contentmarker beta", "c.txt": "contentmarker beta"})

	local := bleve.NewIndexer(t.TempDir())
	_, err := local.Init(t.Context())
	require.NoError(t, err)
	defer local.Close()
	require.NoError(t, index(git.DefaultContext, local, repoID, false))
	require.NoError(t, repo_model.DeleteCodeIndexerRows(db.DefaultContext, repoID))

	actions := contentServer(t)
	// three blobs (b.txt and c.txt share one) in requests of two at most
	defer test.MockVariableValue(&contentMaxBlobs, 2)()
	pod := bleve.NewIndexer(t.TempDir())
	_, err = pod.Init(t.Context())
	require.NoError(t, err)
	defer pod.Close()
	require.NoError(t, index(git.DefaultContext, pod, repoID, false))
	assert.Equal(t, []string{"head", "tree", "blobs", "blobs"}, actions())
	assert.NotEmpty(t, searchFiles(t, pod, repoID, "contentmarker"))
	assert.Equal(t, searchFiles(t, local, repoID, "contentmarker"), searchFiles(t, pod, repoID, "contentmarker"))

	// an update: a changed and a removed file, found by comparing the trees of the two commits
	pushFiles(t, repoID, "", map[string]string{"a.txt": "contentmarker gamma"})
	removeFiles(t, repoID, "b.txt")
	require.NoError(t, index(git.DefaultContext, pod, repoID, false))
	assert.Equal(t, []string{"a.txt: contentmarker gamma", "c.txt: contentmarker beta"}, searchFiles(t, pod, repoID, "contentmarker"))
}

// zoekt indexes every branch in one build: the blobs are read per branch commit (branch2's README.md is its own).
func TestZoektBranchesThroughContentAPI(t *testing.T) {
	unittest.PrepareTestEnv(t)
	idx := zoekt.NewIndexer(t.TempDir())
	if _, err := idx.Init(t.Context()); err != nil {
		t.Skipf("zoekt is not available: %v", err)
	}
	defer idx.Close()
	const repoID = 1
	contentServer(t)
	setPatterns(t, repoID, "branch2")
	require.NoError(t, index(git.DefaultContext, idx, repoID, false))
	found := func(branch string) int {
		_, res, _, err := idx.Search(t.Context(), &internal.SearchOptions{
			RepoIDs: []int64{repoID}, Keyword: "change for branch2", Mode: SearchModeExact, Branch: branch,
			Paginator: &db.ListOptions{Page: 1, PageSize: 20},
		})
		require.NoError(t, err)
		return len(res)
	}
	require.Eventually(t, func() bool { return found("branch2") == 1 }, 5*time.Second, 50*time.Millisecond)
	assert.Zero(t, found(""), "not on the default branch")
}

// A file over MAX_FILE_SIZE is neither asked for nor served, as without the content API.
func TestContentAPISizeLimit(t *testing.T) {
	unittest.PrepareTestEnv(t)
	defer test.MockVariableValue(&setting.Indexer.MaxIndexerFileSize, 64)()
	const repoID = 1
	commit := pushFiles(t, repoID, "", map[string]string{"small.txt": "sizemarker", "big.txt": "sizemarker " + strings.Repeat("x", 64)})
	contentServer(t)
	pod := bleve.NewIndexer(t.TempDir())
	_, err := pod.Init(t.Context())
	require.NoError(t, err)
	defer pod.Close()
	require.NoError(t, index(git.DefaultContext, pod, repoID, false))
	assert.Equal(t, []string{"small.txt: sizemarker"}, searchFiles(t, pod, repoID, "sizemarker"))

	repo, err := repo_model.GetRepositoryByID(t.Context(), repoID)
	require.NoError(t, err)
	files, err := remoteTree(t.Context(), repo, commit)
	require.NoError(t, err)
	i := slices.IndexFunc(files, func(f internal.FileUpdate) bool { return f.Filename == "big.txt" })
	require.GreaterOrEqual(t, i, 0)
	_, err = fetchContent(t.Context(), "blobs", contentRequest{RepoID: repoID, Commit: commit, Blobs: []string{files[i].BlobSha}})
	assert.ErrorContains(t, err, "422", "a blob over MAX_FILE_SIZE is refused")
}

// With a lower MAX_FILE_SIZE on the instances than on the pod, the pod skips the larger files like its own oversize
// files (it learns the instances' limit from the head answer), so no file keeps a repository from being indexed.
func TestContentAPIInstanceSizeLimit(t *testing.T) {
	unittest.PrepareTestEnv(t)
	const repoID = 1
	pushFiles(t, repoID, "", map[string]string{"small.txt": "limitmarker", "big.txt": "limitmarker " + strings.Repeat("x", 64)})
	h := ContentHandler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/head") {
			h.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var head contentHeadResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &head))
		head.MaxFileSize = 64 // as instances with MAX_FILE_SIZE = 64 answer
		require.NoError(t, json.NewEncoder(w).Encode(head))
	}))
	defer srv.Close()
	defer test.MockVariableValue(&setting.Indexer.RepoContentURL, srv.URL)()
	defer internal.RemoteMaxFileSize.Store(0)

	pod := bleve.NewIndexer(t.TempDir())
	_, err := pod.Init(t.Context())
	require.NoError(t, err)
	defer pod.Close()
	require.NoError(t, index(git.DefaultContext, pod, repoID, false))
	assert.Equal(t, []string{"small.txt: limitmarker"}, searchFiles(t, pod, repoID, "limitmarker"))
}

// The content API answers only signed requests for its own host, and only for blobs of the named commit's tree.
func TestContentAPIRefusals(t *testing.T) {
	unittest.PrepareTestEnv(t)
	const repoID = 1
	first := pushFiles(t, repoID, "", map[string]string{"old.txt": "refusalmarker old"})
	removeFiles(t, repoID, "old.txt")
	head := pushFiles(t, repoID, "", map[string]string{"new.txt": "refusalmarker new"})
	contentServer(t)
	repo, err := repo_model.GetRepositoryByID(t.Context(), repoID)
	require.NoError(t, err)
	oldFiles, err := remoteTree(t.Context(), repo, first)
	require.NoError(t, err)
	oldBlob := oldFiles[slices.IndexFunc(oldFiles, func(f internal.FileUpdate) bool { return f.Filename == "old.txt" })].BlobSha

	srv := httptest.NewServer(ContentHandler())
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	signedAt := time.Now
	post := func(action, signedHost string, in contentRequest, sign bool) (int, []byte) {
		t.Helper()
		body, err := json.Marshal(in)
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodPost, srv.URL+contentPrefix+action, bytes.NewReader(body))
		require.NoError(t, err)
		if sign {
			now := signedAt().Unix()
			req.Header.Set(podSignatureHeader, strconv.FormatInt(now, 10)+":"+podSignature(signedHost, contentPrefix+action, now, body))
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, data
	}
	in := contentRequest{RepoID: repoID, Commit: head}
	status, data := post("tree", host, in, true)
	assert.Equal(t, http.StatusOK, status)
	assert.Contains(t, string(data), "new.txt")

	status, _ = post("tree", host, in, false)
	assert.Equal(t, http.StatusUnauthorized, status, "unsigned")
	status, _ = post("tree", "other-instance:3000", in, true)
	assert.Equal(t, http.StatusUnauthorized, status, "signed for another host")
	signedAt = func() time.Time { return time.Now().Add(-2 * time.Minute) }
	status, _ = post("tree", host, in, true)
	assert.Equal(t, http.StatusUnauthorized, status, "signed correctly, but too long ago")
	signedAt = time.Now
	status, _ = post("tree", host, contentRequest{RepoID: repoID, Commit: "main"}, true)
	assert.Equal(t, http.StatusUnprocessableEntity, status, "a ref name, not a commit")
	status, _ = post("tree", host, contentRequest{RepoID: repoID, Commit: strings.Repeat("0", 40)}, true)
	assert.Equal(t, http.StatusNotFound, status, "a commit the repository doesn't have")
	status, _ = post("tree", host, contentRequest{RepoID: 999999, Commit: head}, true)
	assert.Equal(t, http.StatusNotFound, status, "no such repository")

	status, _ = post("blobs", host, contentRequest{RepoID: repoID, Commit: head, Blobs: []string{oldBlob}}, true)
	assert.Equal(t, http.StatusUnprocessableEntity, status, "a blob that is not a file of the commit")
	status, data = post("blobs", host, contentRequest{RepoID: repoID, Commit: first, Blobs: []string{oldBlob}}, true)
	assert.Equal(t, http.StatusOK, status)
	assert.Equal(t, oldBlob+" blob 17\nrefusalmarker old\n", string(data))
	defer test.MockVariableValue(&contentMaxBlobs, 1)()
	status, _ = post("blobs", host, contentRequest{RepoID: repoID, Commit: first, Blobs: []string{oldBlob, oldBlob}}, true)
	assert.Equal(t, http.StatusUnprocessableEntity, status, "more blobs than one request may ask for")

	// the instances that list search pods serve it on their content port (cmd/web.go); the pods' own route is apart
	status, _ = post("list", host, in, true)
	assert.Equal(t, http.StatusUnprocessableEntity, status, "a pod action is no content action")
}
