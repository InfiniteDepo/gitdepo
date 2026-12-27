// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
)

// A search pod never reads the repository volume: it reads what it indexes through the instances, which serve it
// from their own mount at /api/code_search/content (signed like the pod requests, over the instance's host), and
// never wake a project's Git pod for it. Every request names one repository, and the tree and blob requests one
// commit of it: a blob is served only if it is a file of that commit's tree, and not over MAX_FILE_SIZE.

const (
	contentPrefix = "/api/code_search/content/"
	// contentMaxTree bounds the `git ls-tree -r -l` listing of one commit (a few million files)
	contentMaxTree = 512 << 20
)

// contentMaxBlobs is the most blobs one request asks for; a pod asks for more in several requests.
var contentMaxBlobs = 10000

var (
	errContentNotFound = errors.New("not found by the instances")
	fullCommitID       = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	// contentClient waits podIndexTimeout at most: a blob stream is as long as the index run of a repository
	contentClient = &http.Client{Transport: newPodTransport(podIndexTimeout)}
)

type contentRequest struct {
	RepoID int64
	Commit string   `json:",omitempty"`
	Blobs  []string `json:",omitempty"` // blob IDs, in the order the indexer reads them
}

type contentHeadResponse struct {
	Commit      string
	MaxFileSize int64 // the instances' MAX_FILE_SIZE: they serve no larger blob
}

func init() {
	internal.RemoteBlobBatch = remoteBlobBatch
}

// fetchContent posts a content request to the instances; the caller closes the body of the answer.
func fetchContent(ctx context.Context, action string, in contentRequest) (io.ReadCloser, error) {
	req, err := newSignedRequest(ctx, setting.Indexer.RepoContentURL, contentPrefix+action, in)
	if err != nil {
		return nil, err
	}
	resp, err := contentClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("code search content: %w", err)
	}
	if resp.StatusCode == http.StatusOK {
		return resp.Body, nil
	}
	defer resp.Body.Close()
	var e podErrorResponse
	if data, _ := io.ReadAll(io.LimitReader(resp.Body, 4096)); json.Unmarshal(data, &e) == nil && resp.StatusCode == http.StatusNotFound && e.Error == "not_found" {
		return nil, fmt.Errorf("repository %d %s: %w", in.RepoID, in.Commit, errContentNotFound)
	}
	return nil, fmt.Errorf("code search content %s: %s", action, resp.Status)
}

func remoteDefaultBranchSha(ctx context.Context, repo *repo_model.Repository) (string, error) {
	body, err := fetchContent(ctx, "head", contentRequest{RepoID: repo.ID})
	if err != nil {
		return "", err
	}
	defer body.Close()
	var resp contentHeadResponse
	if err := json.NewDecoder(io.LimitReader(body, 4096)).Decode(&resp); err != nil {
		return "", err
	}
	if old := internal.RemoteMaxFileSize.Swap(resp.MaxFileSize); old != resp.MaxFileSize && resp.MaxFileSize > 0 && resp.MaxFileSize < setting.Indexer.MaxIndexerFileSize {
		log.Warn("Code search: the instances' MAX_FILE_SIZE (%d) is below this pod's (%d): larger files are not indexed; set the same value on both", resp.MaxFileSize, setting.Indexer.MaxIndexerFileSize)
	}
	return resp.Commit, nil
}

// remoteTree lists the indexable files of the repository at commit.
func remoteTree(ctx context.Context, repo *repo_model.Repository, commit string) ([]internal.FileUpdate, error) {
	body, err := fetchContent(ctx, "tree", contentRequest{RepoID: repo.ID, Commit: commit})
	if err != nil {
		return nil, err
	}
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, contentMaxTree+1))
	if err != nil {
		return nil, err
	} else if len(data) > contentMaxTree {
		return nil, fmt.Errorf("the tree of repository %d at %s is over %d bytes", repo.ID, commit, contentMaxTree)
	}
	return parseGitLsTreeOutput(data)
}

func remoteGenesisChanges(ctx context.Context, repo *repo_model.Repository, revision string) (*internal.RepoChanges, error) {
	updates, err := remoteTree(ctx, repo, revision)
	if err != nil {
		return nil, err
	}
	return &internal.RepoChanges{Updates: updates}, nil
}

// remoteRepoChanges compares the trees of lastSha and revision: every file whose blob is new or changed is an update,
// every file that is gone a removal, whatever the history between them.
func remoteRepoChanges(ctx context.Context, repo *repo_model.Repository, branch, lastSha, revision string) (*internal.RepoChanges, error) {
	if lastSha == "" {
		return remoteGenesisChanges(ctx, repo, revision)
	}
	old, err := remoteTree(ctx, repo, lastSha)
	if errors.Is(err, errContentNotFound) {
		// the indexed commit is gone (a force push and a gc): rebuild the branch from scratch
		if err := (*globalIndexer.Load()).DeleteBranch(ctx, repo.ID, branch); err != nil {
			return nil, err
		}
		return remoteGenesisChanges(ctx, repo, revision)
	} else if err != nil {
		return nil, err
	}
	updates, err := remoteTree(ctx, repo, revision)
	if err != nil {
		return nil, err
	}
	oldBlobs := make(map[string]string, len(old))
	for _, f := range old {
		oldBlobs[f.Filename] = f.BlobSha
	}
	changes := &internal.RepoChanges{}
	for _, f := range updates {
		if blob, ok := oldBlobs[f.Filename]; !ok || blob != f.BlobSha {
			changes.Updates = append(changes.Updates, f)
		}
		delete(oldBlobs, f.Filename)
	}
	for name := range oldBlobs {
		changes.RemovedFilenames = append(changes.RemovedFilenames, name)
	}
	return changes, nil
}

// remoteBlobBatch streams the blobs of files the indexer reads (internal.WantsContent) from the instances, in
// `git cat-file --batch` form, and hands it to fn as the batch; a blob asked out of that order fails the run.
func remoteBlobBatch(ctx context.Context, repo *repo_model.Repository, commit string, files []internal.FileUpdate, fn func(io.Writer, *bufio.Reader) error) error {
	w := &blobOrder{}
	for _, f := range files {
		if internal.WantsContent(f) {
			w.want = append(w.want, f.BlobSha)
		}
	}
	body := &chainedBlobs{ctx: ctx, req: contentRequest{RepoID: repo.ID, Commit: commit}, rest: w.want}
	defer body.Close()
	return fn(w, bufio.NewReader(body))
}

// chainedBlobs reads the blobs in requests of contentMaxBlobs each, one after the other as the indexer reads on.
type chainedBlobs struct {
	ctx  context.Context
	req  contentRequest
	rest []string
	body io.ReadCloser
}

func (c *chainedBlobs) Read(p []byte) (int, error) {
	for {
		if c.body == nil {
			if len(c.rest) == 0 {
				return 0, io.EOF
			}
			c.req.Blobs = c.rest[:min(len(c.rest), contentMaxBlobs)]
			body, err := fetchContent(c.ctx, "blobs", c.req)
			if err != nil {
				return 0, err
			}
			c.body, c.rest = body, c.rest[len(c.req.Blobs):]
		}
		n, err := c.body.Read(p)
		if errors.Is(err, io.EOF) {
			c.Close()
			if n == 0 {
				continue
			}
			err = nil
		}
		return n, err
	}
}

func (c *chainedBlobs) Close() error {
	if c.body == nil {
		return nil
	}
	err := c.body.Close()
	c.body = nil
	return err
}

// blobOrder takes the blob IDs an indexer writes to its batch and checks they are the ones streamed, in order.
type blobOrder struct {
	want []string
	next int
}

func (w *blobOrder) Write(p []byte) (int, error) {
	for line := range strings.SplitSeq(strings.TrimSuffix(string(p), "\n"), "\n") {
		if w.next >= len(w.want) || line != w.want[w.next] {
			return 0, fmt.Errorf("the indexer asked for blob %q out of the streamed order", line)
		}
		w.next++
	}
	return len(p), nil
}

// ContentHandler serves /api/code_search/content/{action} on the instances that list search pods: head (the
// default branch's commit), tree (`git ls-tree -r -l` of a commit) and blobs (a `git cat-file --batch` of blobs
// of a commit's tree).
func ContentHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, podMaxRequest))
		if err != nil {
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
			return
		}
		if !podSignatureValid(r.Host, r.URL.Path, r.Header.Get(podSignatureHeader), body) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req contentRequest
		if err := json.Unmarshal(body, &req); err != nil || req.RepoID <= 0 {
			writePodAnswer(w, nil, fmt.Errorf("%w: bad repository", internal.ErrInvalidQuery))
			return
		}
		if err := serveContent(r.Context(), w, path.Base(r.URL.Path), &req); err != nil {
			writeContentError(w, err)
		}
	})
}

// errContentWritten: the answer had begun, so only the connection can tell the pod (its stream ends early).
var errContentWritten = errors.New("content answer cut short")

func writeContentError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errContentWritten):
		log.Error("Code search content: %v", err)
		panic(http.ErrAbortHandler)
	case errors.Is(err, errContentNotFound):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(podErrorResponse{Error: "not_found"})
	default:
		writePodAnswer(w, nil, err)
	}
}

func serveContent(ctx context.Context, w http.ResponseWriter, action string, req *contentRequest) error {
	repo, err := repo_model.GetRepositoryByID(ctx, req.RepoID) // a trashed repository is not found either
	if repo_model.IsErrRepoNotExist(err) {
		return errContentNotFound
	} else if err != nil {
		return err
	}
	if action == "head" {
		sha, err := localDefaultBranchSha(ctx, repo)
		if err != nil {
			return errContentNotFound
		}
		w.Header().Set("Content-Type", "application/json")
		return json.NewEncoder(w).Encode(contentHeadResponse{Commit: sha, MaxFileSize: setting.Indexer.MaxIndexerFileSize})
	}
	if action != "tree" && action != "blobs" {
		return fmt.Errorf("%w: unknown action", internal.ErrInvalidQuery)
	}
	if !fullCommitID.MatchString(req.Commit) {
		return fmt.Errorf("%w: not a commit ID", internal.ErrInvalidQuery)
	}
	dir := repo.RepoPath()
	// only a missing commit is "not found": any other failure is worth a retry
	kind, _, err := git.NewCommand(ctx, "cat-file", "--batch-check").RunStdString(&git.RunOpts{Dir: dir, Stdin: strings.NewReader(req.Commit + "\n")})
	if err != nil {
		return err
	} else if f := strings.Fields(kind); len(f) < 2 || f[1] != "commit" {
		return errContentNotFound
	}
	lsTree := git.NewCommand(ctx, "ls-tree", "--full-tree", "-l", "-r").AddDynamicArguments(req.Commit)
	if action == "tree" {
		w.Header().Set("Content-Type", "application/octet-stream")
		if err := lsTree.Run(&git.RunOpts{Dir: dir, Stdout: &treeFiles{out: w}}); err != nil {
			return fmt.Errorf("%w: %w", errContentWritten, err)
		}
		return nil
	}

	// only blobs of the commit's tree, each one the indexer would read: the listing is read once and only the
	// requested blobs are kept of it
	if len(req.Blobs) > contentMaxBlobs {
		return fmt.Errorf("%w: over %d blobs", internal.ErrInvalidQuery, contentMaxBlobs)
	}
	files := &treeFiles{sizes: make(map[string]int64, len(req.Blobs))}
	for _, blob := range req.Blobs {
		files.sizes[blob] = -1
	}
	if err := lsTree.Run(&git.RunOpts{Dir: dir, Stdout: files}); err != nil {
		return err
	}
	// a blob asked twice (two files with the same content) is streamed twice
	var stdin bytes.Buffer
	for _, blob := range req.Blobs {
		if size := files.sizes[blob]; size < 0 {
			return fmt.Errorf("%w: blob %q is not a file of %s", internal.ErrInvalidQuery, blob, req.Commit)
		} else if size > setting.Indexer.MaxIndexerFileSize {
			return fmt.Errorf("%w: blob %q is over MAX_FILE_SIZE", internal.ErrInvalidQuery, blob)
		}
		stdin.WriteString(blob + "\n")
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	if err := git.NewCommand(ctx, "cat-file", "--batch").Run(&git.RunOpts{Dir: dir, Stdin: &stdin, Stdout: w}); err != nil {
		return fmt.Errorf("%w: %w", errContentWritten, err)
	}
	return nil
}

// treeFiles takes a `git ls-tree -r -l` listing of at most contentMaxTree bytes: it copies it to out, or keeps the
// size of each regular or executable file whose blob is a key of sizes.
type treeFiles struct {
	out     io.Writer
	sizes   map[string]int64
	n       int
	partial []byte
}

func (t *treeFiles) Write(p []byte) (int, error) {
	if t.n += len(p); t.n > contentMaxTree {
		return 0, fmt.Errorf("the tree is over %d bytes", contentMaxTree)
	}
	if t.out != nil {
		return t.out.Write(p)
	}
	t.partial = append(t.partial, p...)
	data := t.partial
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		// <mode> SP <type> SP <object> SP <size> TAB <path>
		head, _, _ := bytes.Cut(data[:i], []byte{'\t'})
		if f := strings.Fields(string(head)); len(f) == 4 && (f[0] == "100644" || f[0] == "100755") {
			if _, ok := t.sizes[f[2]]; ok {
				if size, err := strconv.ParseInt(f[3], 10, 64); err == nil {
					t.sizes[f[2]] = size
				}
			}
		}
		data = data[i+1:]
	}
	t.partial = append(t.partial[:0], data...)
	return len(p), nil
}
