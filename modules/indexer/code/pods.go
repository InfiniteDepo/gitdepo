// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/container"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/indexer/code/zoekt"
	"forgejo.org/modules/json"
	"forgejo.org/modules/keying"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
)

// Search pods hold the code index (REPO_INDEXER_SEARCH_POD), each one the repositories whose ID modulo the number
// of pods is its position in REPO_INDEXER_SEARCH_PODS. The instances that list them keep no index: they hand each
// queued repository to its pod, which indexes it, and send every search to the pods that hold one of the
// repositories the searcher may read, each with only its own of them, then merge the answers. A pod searches only
// the repositories it is sent, and an answer about any other one fails the search, so hidden equals missing holds
// for the results, the totals and the language counts whatever the number of pods. Requests are signed with a key
// derived from SECRET_KEY, which every instance and pod shares.

const (
	podSignatureHeader = "X-Gitdepo-Search-Pod"
	// podSignatureMaxAge bounds the clock skew between an instance and a pod, and how long a request can be replayed:
	// every pod request is a search, a list or an idempotent index or delete.
	podSignatureMaxAge = time.Minute
	podMaxRequest      = 16 << 20 // a readable set of a few million repository IDs
	podMaxResponse     = 64 << 20 // MaxSearchWindow results with their chunks
	podSearchTimeout   = 30 * time.Second
	podCallTimeout     = time.Minute
)

type podSearchRequest struct {
	RepoIDs     []int64
	Keyword     string
	Language    string
	Filename    string
	Mode        internal.CodeSearchMode
	Branch      string
	AllBranches bool
	// Take is how many of the best results the pod returns: the skip and take of the whole search, since the
	// merged page can come from any pod.
	Take int
}

type podSearchResponse struct {
	Total     int64
	Results   []*internal.SearchResult
	Languages []*internal.SearchResultLanguages
}

type podRepoRequest struct {
	RepoID  int64
	Branch  string `json:",omitempty"` // delete: only this branch
	Reindex bool   `json:",omitempty"` // index
}

type podListResponse struct {
	RepoIDs []int64
}

type podErrorResponse struct {
	Error   string // busy, invalid, too_expensive, internal
	Message string `json:",omitempty"`
}

var errPodForeignResult = errors.New("a search pod answered for a repository it was not asked about")

func podSignature(urlPath string, unix int64, body []byte) string {
	mac := hmac.New(sha256.New, keying.MACKey(keying.CodeSearchPod))
	_, _ = fmt.Fprintf(mac, "%s\n%d\n", urlPath, unix)
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// searchPods is the indexer of an instance with REPO_INDEXER_SEARCH_PODS.
type searchPods struct {
	pods      []string
	client    *http.Client
	formatter internal.ResultFormatter
	regex     bool
}

var (
	_ internal.Indexer       = (*searchPods)(nil)
	_ internal.RegexSearcher = (*searchPods)(nil)
	_ internal.RepoLister    = (*searchPods)(nil)
)

var podsRouter struct {
	sync.Mutex
	pods []string
	r    *searchPods
}

// currentIndexer is the search pods while REPO_INDEXER_SEARCH_PODS is set, else this instance's index.
func currentIndexer() internal.Indexer {
	pods := setting.Indexer.RepoSearchPods
	if len(pods) == 0 {
		return *globalIndexer.Load()
	}
	podsRouter.Lock()
	defer podsRouter.Unlock()
	if podsRouter.r == nil || !slices.Equal(podsRouter.pods, pods) {
		r := &searchPods{
			pods:   slices.Clone(pods),
			client: &http.Client{Transport: &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 32}},
		}
		// the pods answer in the format of their indexer type: format and offer regex as it does
		if setting.Indexer.RepoType == "zoekt" {
			z := zoekt.NewIndexer("")
			r.formatter, r.regex = z.Formatter(), z.SupportsRegex()
		}
		podsRouter.pods, podsRouter.r = r.pods, r
	}
	return podsRouter.r
}

func (p *searchPods) pod(repoID int64) string {
	return p.pods[repoID%int64(len(p.pods))]
}

// call posts in to a pod's action and decodes its answer into out (nil: none).
func (p *searchPods) call(ctx context.Context, pod, action string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	urlPath := "/api/code_search/" + action
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, pod+urlPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	unix := time.Now().Unix()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(podSignatureHeader, strconv.FormatInt(unix, 10)+":"+podSignature(urlPath, unix, body))
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("search pod %s: %w", pod, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, podMaxResponse+1))
	if err != nil {
		return fmt.Errorf("search pod %s: %w", pod, err)
	} else if len(data) > podMaxResponse {
		return fmt.Errorf("search pod %s: answer over %d bytes", pod, podMaxResponse)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		if out == nil {
			return nil
		}
		return json.Unmarshal(data, out)
	case http.StatusServiceUnavailable:
		return ErrSearchBusy
	case http.StatusConflict:
		return errIndexBusy
	case http.StatusUnprocessableEntity:
		var e podErrorResponse
		_ = json.Unmarshal(data, &e)
		if e.Error == "too_expensive" {
			return internal.ErrQueryTooExpensive
		}
		return fmt.Errorf("%w: %s", internal.ErrInvalidQuery, e.Message)
	}
	return fmt.Errorf("search pod %s: %s %s", pod, action, resp.Status)
}

func (p *searchPods) Init(context.Context) (bool, error) { return true, nil }

func (p *searchPods) Ping(ctx context.Context) error {
	for _, pod := range p.pods {
		if err := p.call(ctx, pod, "ping", struct{}{}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (p *searchPods) Close() { p.client.CloseIdleConnections() }

func (p *searchPods) SupportsRegex() bool { return p.regex }

func (p *searchPods) Formatter() internal.ResultFormatter { return p.formatter }

// Index is never called: a pod indexes the repositories it is handed (indexOnPod) itself.
func (p *searchPods) Index(context.Context, *repo_model.Repository, string, string, bool, *internal.RepoChanges) error {
	return errors.New("the search pods index repositories themselves")
}

// indexOnPod has the repository's pod run the queue item.
func (p *searchPods) indexOnPod(ctx context.Context, repoID int64, reindex bool) error {
	return p.call(ctx, p.pod(repoID), "index", podRepoRequest{RepoID: repoID, Reindex: reindex}, nil)
}

func (p *searchPods) Delete(ctx context.Context, repoID int64) error {
	ctx, cancel := context.WithTimeout(ctx, podCallTimeout)
	defer cancel()
	return p.call(ctx, p.pod(repoID), "delete", podRepoRequest{RepoID: repoID}, nil)
}

func (p *searchPods) DeleteBranch(ctx context.Context, repoID int64, branch string) error {
	ctx, cancel := context.WithTimeout(ctx, podCallTimeout)
	defer cancel()
	return p.call(ctx, p.pod(repoID), "delete", podRepoRequest{RepoID: repoID, Branch: branch}, nil)
}

// IndexedRepoIDs lists the repositories of every pod; one that doesn't answer fails the list.
func (p *searchPods) IndexedRepoIDs(ctx context.Context) ([]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, podCallTimeout)
	defer cancel()
	var ids []int64
	for _, pod := range p.pods {
		var resp podListResponse
		if err := p.call(ctx, pod, "list", struct{}{}, &resp); err != nil {
			return nil, err
		}
		ids = append(ids, resp.RepoIDs...)
	}
	return ids, nil
}

// Search sends each pod only its own of opts.RepoIDs (a pod with none is not asked: no IDs would search every
// repository) and merges the answers: totals and language counts add up, results are ordered by score.
func (p *searchPods) Search(ctx context.Context, opts *internal.SearchOptions) (int64, []*internal.SearchResult, []*internal.SearchResultLanguages, error) {
	skip, take := 0, internal.MaxSearchWindow
	if opts.Paginator != nil {
		skip, take = opts.GetSkipTake()
	}
	byPod := make(map[string][]int64, len(p.pods))
	for _, id := range opts.RepoIDs {
		byPod[p.pod(id)] = append(byPod[p.pod(id)], id)
	}
	ctx, cancel := context.WithTimeout(ctx, podSearchTimeout)
	defer cancel()

	answers := make([]podSearchResponse, 0, len(byPod))
	errs := make([]error, 0, len(byPod))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for pod, ids := range byPod {
		wg.Go(func() {
			var resp podSearchResponse
			err := p.call(ctx, pod, "search", podSearchRequest{
				RepoIDs: ids, Keyword: opts.Keyword, Language: opts.Language, Filename: opts.Filename, Mode: opts.Mode,
				Branch: opts.Branch, AllBranches: opts.AllBranches, Take: skip + take,
			}, &resp)
			if err == nil {
				asked := container.SetOf(ids...)
				for _, r := range resp.Results {
					if !asked.Contains(r.RepoID) {
						err = fmt.Errorf("%w: %s, repository %d", errPodForeignResult, pod, r.RepoID)
						break
					}
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				cancel() // the search fails as a whole: a part of the results would rank and count wrong
				errs = append(errs, err)
			} else {
				answers = append(answers, resp)
			}
		})
	}
	wg.Wait()
	if len(errs) > 0 {
		return 0, nil, nil, mergePodErrors(errs)
	}
	return mergePodAnswers(answers, skip, take)
}

// mergePodErrors returns the error the caller can act on first: busy, then an invalid query, then the first one.
func mergePodErrors(errs []error) error {
	for _, target := range []error{ErrSearchBusy, internal.ErrQueryTooExpensive, internal.ErrInvalidQuery} {
		for _, err := range errs {
			if errors.Is(err, target) {
				return err
			}
		}
	}
	for _, err := range errs {
		if !errors.Is(err, context.Canceled) {
			return err
		}
	}
	return errs[0]
}

func mergePodAnswers(answers []podSearchResponse, skip, take int) (int64, []*internal.SearchResult, []*internal.SearchResultLanguages, error) {
	var total int64
	var results []*internal.SearchResult
	counts := map[string]*internal.SearchResultLanguages{}
	var langs []*internal.SearchResultLanguages
	for _, a := range answers {
		total += a.Total
		results = append(results, a.Results...)
		for _, l := range a.Languages {
			if c, ok := counts[l.Language]; ok {
				c.Count += l.Count
			} else {
				c := *l
				counts[l.Language] = &c
				langs = append(langs, &c)
			}
		}
	}
	if len(answers) > 1 {
		// a stable sort keeps each pod's own order among equal scores
		slices.SortStableFunc(results, func(a, b *internal.SearchResult) int {
			if a.Score != b.Score {
				if a.Score > b.Score {
					return -1
				}
				return 1
			}
			return 0
		})
		slices.SortStableFunc(langs, func(a, b *internal.SearchResultLanguages) int {
			if a.Count != b.Count {
				return b.Count - a.Count
			}
			return strings.Compare(a.Language, b.Language)
		})
	}
	if skip >= len(results) {
		results = nil
	} else {
		results = results[skip:min(skip+take, len(results))]
	}
	return total, results, langs, nil
}

// ServePod serves /api/code_search on a search pod, with this instance's own index.
func ServePod(w http.ResponseWriter, r *http.Request) {
	PodHandler(*globalIndexer.Load()).ServeHTTP(w, r)
}

// PodHandler serves the search pod requests of the instances with idx.
func PodHandler(idx internal.Indexer) http.Handler {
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
		if !podSignatureValid(r.URL.Path, r.Header.Get(podSignatureHeader), body) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		out, err := servePodAction(r.Context(), idx, path.Base(r.URL.Path), body)
		writePodAnswer(w, out, err)
	})
}

func podSignatureValid(urlPath, header string, body []byte) bool {
	unixText, sig, ok := strings.Cut(header, ":")
	if !ok {
		return false
	}
	unix, err := strconv.ParseInt(unixText, 10, 64)
	if err != nil || time.Since(time.Unix(unix, 0)).Abs() > podSignatureMaxAge {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(podSignature(urlPath, unix, body)))
}

func servePodAction(ctx context.Context, idx internal.Indexer, action string, body []byte) (any, error) {
	switch action {
	case "ping":
		return struct{}{}, idx.Ping(ctx)
	case "list":
		lister, ok := idx.(internal.RepoLister)
		if !ok {
			return podListResponse{}, nil
		}
		ids, err := lister.IndexedRepoIDs(ctx)
		return podListResponse{RepoIDs: ids}, err
	case "search":
		var req podSearchRequest
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, fmt.Errorf("%w: %w", internal.ErrInvalidQuery, err)
		}
		return podSearch(ctx, idx, &req)
	case "index", "delete":
		var req podRepoRequest
		if err := json.Unmarshal(body, &req); err != nil || req.RepoID <= 0 {
			return nil, fmt.Errorf("%w: bad repository", internal.ErrInvalidQuery)
		}
		if action == "index" {
			return struct{}{}, index(ctx, idx, req.RepoID, req.Reindex)
		} else if req.Branch != "" {
			return struct{}{}, idx.DeleteBranch(ctx, req.RepoID, req.Branch)
		}
		return struct{}{}, idx.Delete(ctx, req.RepoID)
	}
	return nil, fmt.Errorf("%w: unknown action", internal.ErrInvalidQuery)
}

// podSearch searches the repositories of req only, in one of this pod's search slots.
func podSearch(ctx context.Context, idx internal.Indexer, req *podSearchRequest) (*podSearchResponse, error) {
	if len(req.RepoIDs) == 0 {
		return &podSearchResponse{}, nil // never "every repository"
	}
	if len(req.Keyword) > internal.MaxKeywordLength || len(req.Filename) > internal.MaxKeywordLength || req.Take <= 0 || req.Take > internal.MaxSearchWindow {
		return nil, fmt.Errorf("%w: out of bounds", internal.ErrInvalidQuery)
	}
	release, err := takeSearchSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	total, results, langs, err := idx.Search(ctx, &internal.SearchOptions{
		RepoIDs: req.RepoIDs, Keyword: req.Keyword, Language: req.Language, Filename: req.Filename, Mode: req.Mode,
		Branch: req.Branch, AllBranches: req.AllBranches, Paginator: db.NewAbsoluteListOptions(0, req.Take),
	})
	if err != nil {
		return nil, err
	}
	return &podSearchResponse{Total: total, Results: results, Languages: langs}, nil
}

func writePodAnswer(w http.ResponseWriter, out any, err error) {
	status := http.StatusOK
	switch {
	case err == nil:
	case errors.Is(err, ErrSearchBusy):
		status, out = http.StatusServiceUnavailable, podErrorResponse{Error: "busy"}
	case errors.Is(err, errIndexBusy):
		status, out = http.StatusConflict, podErrorResponse{Error: "busy"}
	case errors.Is(err, internal.ErrQueryTooExpensive):
		status, out = http.StatusUnprocessableEntity, podErrorResponse{Error: "too_expensive"}
	case errors.Is(err, internal.ErrInvalidQuery):
		status, out = http.StatusUnprocessableEntity, podErrorResponse{Error: "invalid", Message: err.Error()}
	default:
		log.Error("Code search pod: %v", err)
		status, out = http.StatusInternalServerError, podErrorResponse{Error: "internal"}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)
}
