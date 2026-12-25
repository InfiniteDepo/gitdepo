// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package code

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/container"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/indexer/code/codequery"
	"forgejo.org/modules/indexer/code/internal"
	"forgejo.org/modules/indexer/code/zoekt"
	"forgejo.org/modules/json"
	"forgejo.org/modules/keying"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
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
	// podIndexTimeout bounds the index run of one repository on its pod, a full index of a large one included.
	podIndexTimeout = 30 * time.Minute
	// podPingTTL keeps IsAvailable, which repository pages call, from asking the pods on every request.
	podPingTTL = 5 * time.Second
)

// podPingTimeout keeps IsAvailable from waiting for a hung pod.
var podPingTimeout = 2 * time.Second

type podSearchRequest struct {
	RepoIDs     []int64
	Keyword     string
	Language    string
	Filename    string
	Mode        internal.CodeSearchMode
	Branch      string
	AllBranches bool
	Query       *codequery.Query `json:",omitempty"`
	CountRepos  bool             `json:",omitempty"`
	// Take is how many of the best results the pod returns: the skip and take of the whole search, since the
	// merged page can come from any pod.
	Take int
}

type podSearchResponse struct {
	Total     int64
	Results   []*internal.SearchResult
	Languages []*internal.SearchResultLanguages
	Repos     []*internal.SearchResultRepo `json:",omitempty"`
	Partial   bool                         `json:",omitempty"`
}

type podRepoRequest struct {
	RepoID  int64
	Branch  string `json:",omitempty"` // delete: only this branch
	Reindex bool   `json:",omitempty"` // index
	Set     string `json:",omitempty"` // index: the index set, whose state the pod reads and writes
}

// podStateResponse tells an instance whether a pod's index was empty when it started serving (Generation: once per
// start), so its repositories are queued once (watchPods).
type podStateResponse struct {
	Generation string
	Empty      bool
}

type podListResponse struct {
	RepoIDs []int64
}

type podErrorResponse struct {
	Error   string // busy, invalid, too_expensive, internal
	Message string `json:",omitempty"`
}

var errPodForeignResult = errors.New("a search pod answered for a repository it was not asked about")

// podSignature signs a request to host (the pod it is sent to, so it can't be replayed on another pod), urlPath and
// body at unix.
func podSignature(host, urlPath string, unix int64, body []byte) string {
	mac := hmac.New(sha256.New, keying.MACKey(keying.CodeSearchPod))
	_, _ = fmt.Fprintf(mac, "%s\n%s\n%d\n", strings.ToLower(host), urlPath, unix)
	_, _ = mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// searchPods is the indexer of an instance with REPO_INDEXER_SEARCH_PODS.
type searchPods struct {
	pods []string
	// client waits podSearchTimeout at most for an answer to begin; indexClient podIndexTimeout (index runs).
	client, indexClient *http.Client
	formatter           internal.ResultFormatter
	regex               bool
	symbols             bool

	pingMu  sync.Mutex
	pingAt  time.Time
	pingErr error
}

func newPodTransport(responseHeaderTimeout time.Duration) *http.Transport {
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: responseHeaderTimeout,
		MaxIdleConnsPerHost:   32,
	}
}

var (
	_ internal.Indexer        = (*searchPods)(nil)
	_ internal.RegexSearcher  = (*searchPods)(nil)
	_ internal.SymbolSearcher = (*searchPods)(nil)
	_ internal.RepoLister     = (*searchPods)(nil)
)

var podsRouter struct {
	sync.Mutex
	byPods map[string]*searchPods
}

// currentIndexer is the search pods of the blue set while REPO_INDEXER_SEARCH_PODS is set, else this instance's
// index. The sets share the indexer type, so it tells the formatter and regex support of every set; searches go
// to the active set (activeIndexer).
func currentIndexer() internal.Indexer {
	if len(setting.Indexer.RepoSearchPods) == 0 {
		return *globalIndexer.Load()
	}
	return podsOf(setting.Indexer.RepoSearchPods)
}

// podsOf is the indexer of one set's pods, kept as long as the list is the same.
func podsOf(pods []string) *searchPods {
	podsRouter.Lock()
	defer podsRouter.Unlock()
	key := strings.Join(pods, ",")
	if r, ok := podsRouter.byPods[key]; ok {
		return r
	}
	r := &searchPods{
		pods:        slices.Clone(pods),
		client:      &http.Client{Transport: newPodTransport(podSearchTimeout)},
		indexClient: &http.Client{Transport: newPodTransport(podIndexTimeout)},
	}
	// the pods answer in the format of their indexer type: format and offer regex as it does
	if setting.Indexer.RepoType == "zoekt" {
		z := zoekt.NewIndexer("")
		r.formatter, r.regex, r.symbols = z.Formatter(), z.SupportsRegex(), z.SupportsSymbols()
	}
	if podsRouter.byPods == nil {
		podsRouter.byPods = map[string]*searchPods{}
	}
	podsRouter.byPods[key] = r
	return r
}

func (p *searchPods) pod(repoID int64) string {
	return p.pods[repoID%int64(len(p.pods))]
}

// call posts in to a pod's action and decodes its answer into out (nil: none).
func (p *searchPods) call(ctx context.Context, pod, action string, in, out any) error {
	return p.callWith(ctx, p.client, pod, action, in, out)
}

// newSignedRequest posts in to base+urlPath, signed for the host it is sent to.
func newSignedRequest(ctx context.Context, base, urlPath string, in any) (*http.Request, error) {
	body, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+urlPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	unix := time.Now().Unix()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(podSignatureHeader, strconv.FormatInt(unix, 10)+":"+podSignature(req.URL.Host, urlPath, unix, body))
	return req, nil
}

func (p *searchPods) callWith(ctx context.Context, client *http.Client, pod, action string, in, out any) error {
	req, err := newSignedRequest(ctx, pod, "/api/code_search/"+action, in)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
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
	if resp.StatusCode == http.StatusOK {
		if out == nil {
			return nil
		}
		return json.Unmarshal(data, out)
	}
	// only the pod's own answers mean busy or a bad query: a 503 of a proxy or a pod starting up is an error
	var e podErrorResponse
	if json.Unmarshal(data, &e) == nil {
		switch {
		case resp.StatusCode == http.StatusServiceUnavailable && e.Error == "busy":
			return ErrSearchBusy
		case resp.StatusCode == http.StatusConflict && e.Error == "busy":
			return errIndexBusy
		case resp.StatusCode == http.StatusUnprocessableEntity && e.Error == "too_expensive":
			return internal.ErrQueryTooExpensive
		case resp.StatusCode == http.StatusUnprocessableEntity && e.Error == "invalid":
			return fmt.Errorf("%w: %s", internal.ErrInvalidQuery, e.Message)
		}
	}
	return fmt.Errorf("search pod %s: %s %s", pod, action, resp.Status)
}

func (p *searchPods) Init(context.Context) (bool, error) { return true, nil }

// Ping asks every pod at once, waits podPingTimeout at most, and keeps the answer for podPingTTL.
func (p *searchPods) Ping(ctx context.Context) error {
	p.pingMu.Lock()
	defer p.pingMu.Unlock()
	if !p.pingAt.IsZero() && time.Since(p.pingAt) < podPingTTL {
		return p.pingErr
	}
	ctx, cancel := context.WithTimeout(ctx, podPingTimeout)
	defer cancel()
	errs := make([]error, len(p.pods))
	var wg sync.WaitGroup
	for i, pod := range p.pods {
		wg.Go(func() { errs[i] = p.call(ctx, pod, "ping", struct{}{}, nil) })
	}
	wg.Wait()
	p.pingAt, p.pingErr = time.Now(), errors.Join(errs...)
	return p.pingErr
}

func (p *searchPods) Close() { p.client.CloseIdleConnections() }

func (p *searchPods) SupportsRegex() bool { return p.regex }

func (p *searchPods) SupportsSymbols() bool { return p.symbols }

func (p *searchPods) Formatter() internal.ResultFormatter { return p.formatter }

// Index is never called: a pod indexes the repositories it is handed (indexOnPod) itself.
func (p *searchPods) Index(context.Context, *repo_model.Repository, string, string, bool, *internal.RepoChanges) error {
	return errors.New("the search pods index repositories themselves")
}

// indexOnPod has the repository's pod run the queue item, with the index state of set (its key in the database).
func (p *searchPods) indexOnPod(ctx context.Context, set string, repoID int64, reindex bool) error {
	ctx, cancel := context.WithTimeout(ctx, podIndexTimeout)
	defer cancel()
	return p.callWith(ctx, p.indexClient, p.pod(repoID), "index", podRepoRequest{RepoID: repoID, Reindex: reindex, Set: set}, nil)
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

// IndexedRepoIDs lists the repositories every pod holds documents of; one that doesn't answer fails the list. A pod's
// documents of a repository that belongs to another pod (left there when the number of pods changed) are deleted
// on that pod at once, as nothing would ever search or update them, and they could come back stale if the number
// changed back; so the list holds only repositories on their own pod, and a delete routed by ID reaches them.
func (p *searchPods) IndexedRepoIDs(ctx context.Context) ([]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, podCallTimeout)
	defer cancel()
	var ids []int64
	for _, pod := range p.pods {
		var resp podListResponse
		if err := p.call(ctx, pod, "list", struct{}{}, &resp); err != nil {
			return nil, err
		}
		for _, id := range resp.RepoIDs {
			if p.pod(id) == pod {
				ids = append(ids, id)
			} else if err := p.call(ctx, pod, "delete", podRepoRequest{RepoID: id}, nil); err != nil {
				return nil, err
			}
		}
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

	// answers and errors by pod position, so the merge sees them in one order however the pods answer
	answers := make([]*podSearchResponse, len(p.pods))
	errs := make([]error, len(p.pods))
	var wg sync.WaitGroup
	for i, pod := range p.pods {
		ids := byPod[pod]
		if len(ids) == 0 {
			continue
		}
		wg.Go(func() {
			var resp podSearchResponse
			err := p.call(ctx, pod, "search", podSearchRequest{
				RepoIDs: ids, Keyword: opts.Keyword, Language: opts.Language, Filename: opts.Filename, Mode: opts.Mode,
				Branch: opts.Branch, AllBranches: opts.AllBranches, Query: opts.Query, CountRepos: opts.Report != nil && opts.Report.CountFacets, Take: skip + take,
			}, &resp)
			if err == nil {
				asked := container.SetOf(ids...)
				for _, r := range resp.Results {
					if !asked.Contains(r.RepoID) {
						err = fmt.Errorf("%w: %s, repository %d", errPodForeignResult, pod, r.RepoID)
						break
					}
				}
				for _, r := range resp.Repos {
					if !asked.Contains(r.RepoID) {
						err = fmt.Errorf("%w: %s, repository %d", errPodForeignResult, pod, r.RepoID)
						break
					}
				}
			}
			if err != nil {
				cancel() // the search fails as a whole: a part of the results would rank and count wrong
				errs[i] = err
			} else {
				answers[i] = &resp
			}
		})
	}
	wg.Wait()
	if errs := slices.DeleteFunc(errs, func(err error) bool { return err == nil }); len(errs) > 0 {
		return 0, nil, nil, mergePodErrors(errs)
	}
	var got []podSearchResponse
	for _, a := range answers {
		if a != nil {
			got = append(got, *a)
		}
	}
	if opts.Report != nil {
		opts.Report.Repos = mergePodRepos(got)
		opts.Report.Partial = slices.ContainsFunc(got, func(a podSearchResponse) bool { return a.Partial })
	}
	return mergePodAnswers(got, skip, take)
}

// mergePodRepos lists the repository counts of the pods (each repository is on one pod), most first.
func mergePodRepos(answers []podSearchResponse) []*internal.SearchResultRepo {
	var repos []*internal.SearchResultRepo
	for _, a := range answers {
		repos = append(repos, a.Repos...)
	}
	slices.SortFunc(repos, func(a, b *internal.SearchResultRepo) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.RepoID, b.RepoID))
	})
	return repos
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
	// equal scores are ordered by repository, file and position, so a page is the same on every request; each pod
	// still cuts its own list at skip+take in its engine's order, so which of many equal-score hits of one pod
	// make it into the window is that engine's choice
	slices.SortStableFunc(results, func(a, b *internal.SearchResult) int {
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		if a.RepoID != b.RepoID {
			return cmp.Compare(a.RepoID, b.RepoID)
		}
		if c := strings.Compare(a.Filename, b.Filename); c != 0 {
			return c
		}
		return cmp.Compare(a.StartIndex, b.StartIndex)
	})
	slices.SortStableFunc(langs, func(a, b *internal.SearchResultLanguages) int {
		if a.Count != b.Count {
			return b.Count - a.Count
		}
		return strings.Compare(a.Language, b.Language)
	})
	if skip >= len(results) {
		results = nil
	} else {
		results = results[skip:min(skip+take, len(results))]
	}
	return total, results, langs, nil
}

var servedPod atomic.Pointer[struct {
	idx internal.Indexer
	h   http.Handler
}]

// ServePod serves /api/code_search on a search pod, with this instance's own index.
func ServePod(w http.ResponseWriter, r *http.Request) {
	idx := *globalIndexer.Load()
	served := servedPod.Load()
	if served == nil || served.idx != idx {
		next := &struct {
			idx internal.Indexer
			h   http.Handler
		}{idx, PodHandler(idx)}
		if servedPod.CompareAndSwap(served, next) {
			served = next
		} else if served = servedPod.Load(); served.idx != idx {
			served = next // the index changed again meanwhile: answer with this one, the next request settles it
		}
	}
	served.h.ServeHTTP(w, r)
}

// PodHandler serves the search pod requests of the instances with idx. Whether idx is empty is read once, before
// the first request is served.
func PodHandler(idx internal.Indexer) http.Handler {
	state := podStateResponse{Generation: util.CryptoRandomString(util.RandomStringMedium)}
	if lister, ok := idx.(internal.RepoLister); ok {
		ids, err := lister.IndexedRepoIDs(graceful.GetManager().ShutdownContext())
		state.Empty = err == nil && len(ids) == 0
	}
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
		action := path.Base(r.URL.Path)
		if action == "state" {
			writePodAnswer(w, state, nil)
			return
		}
		out, err := servePodAction(r.Context(), idx, action, body)
		writePodAnswer(w, out, err)
	})
}

func podSignatureValid(host, urlPath, header string, body []byte) bool {
	unixText, sig, ok := strings.Cut(header, ":")
	if !ok {
		return false
	}
	unix, err := strconv.ParseInt(unixText, 10, 64)
	if err != nil || time.Since(time.Unix(unix, 0)).Abs() > podSignatureMaxAge {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(podSignature(host, urlPath, unix, body)))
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
			return struct{}{}, index(repo_model.WithCodeIndexSet(ctx, req.Set), idx, req.RepoID, req.Reindex)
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
	// a mode this pod doesn't know, or symbols on an indexer without them, would run as another search
	switch req.Mode {
	case internal.CodeSearchModeExact, internal.CodeSearchModeUnion, internal.CodeSearchModeFuzzy, internal.CodeSearchModeRegex:
	case internal.CodeSearchModeSymbol:
		if s, ok := idx.(internal.SymbolSearcher); !ok || !s.SupportsSymbols() {
			return nil, ErrSymbolsNotSupported
		}
	default:
		return nil, fmt.Errorf("%w: unknown mode", internal.ErrInvalidQuery)
	}
	release, err := takeSearchSlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var report *internal.SearchReport
	if req.CountRepos {
		report = &internal.SearchReport{CountFacets: true}
	}
	total, results, langs, err := idx.Search(ctx, &internal.SearchOptions{
		RepoIDs: req.RepoIDs, Keyword: req.Keyword, Language: req.Language, Filename: req.Filename, Mode: req.Mode,
		Branch: req.Branch, AllBranches: req.AllBranches, Query: req.Query, Report: report, Paginator: db.NewAbsoluteListOptions(0, req.Take),
	})
	if err != nil {
		return nil, err
	}
	resp := &podSearchResponse{Total: total, Results: results, Languages: langs}
	if report != nil {
		resp.Repos, resp.Partial = report.Repos, report.Partial
	}
	return resp, nil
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
