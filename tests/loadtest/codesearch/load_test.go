// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build loadtest

package codesearch

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	access_model "forgejo.org/models/perm/access"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/modules/cache"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/services/codesearch"
	org_service "forgejo.org/services/org"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/require"
)

func newRand(seed int64, stream int) *rand.Rand {
	return rand.New(rand.NewSource(seed*7919 + int64(stream)))
}

// churnState takes the churned repositories out of a team of "few" and puts them back while the searches run, so
// the cached readable sets go stale and the live permission check has to catch it.
type churnState struct {
	team   *organization.Team
	user   string
	repos  []*repo_model.Repository
	mu     sync.Mutex
	events map[int64][]churnEvent // per repository, in time order
	count  int
}

type churnEvent struct {
	at       time.Time
	readable bool
}

func (c *churnState) churned(s *searcher, id int64) bool {
	_, ok := c.events[id]
	return ok && s.name == c.user
}

func (c *churnState) readableNow(s *searcher, id int64) bool {
	if !c.churned(s, id) {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ev := c.events[id]
	return ev[len(ev)-1].readable
}

// readableDuring tells if s could read id at some time between start and end: at either end, or in between because
// the grant changed meanwhile.
func (c *churnState) readableDuring(id int64, start, end time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	readable := false
	for _, e := range c.events[id] {
		if e.at.After(end) {
			break
		}
		if !e.at.After(start) {
			readable = e.readable // the state at start
		} else {
			return true // changed during the search: either side may have been seen
		}
	}
	return readable
}

// run toggles one repository every interval until ctx ends. A grant is recorded from before the change, a revoke
// from after it: the recorded readable window always covers the real one, so a reported leak is a real one.
func (c *churnState) run(ctx context.Context, interval time.Duration) error {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for k := 0; ; k++ {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		repo := c.repos[k%len(c.repos)]
		c.mu.Lock()
		ev := c.events[repo.ID]
		grant := !ev[len(ev)-1].readable
		if grant {
			c.events[repo.ID] = append(ev, churnEvent{at: time.Now(), readable: true})
		}
		c.mu.Unlock()
		var err error
		if grant {
			err = org_service.TeamAddRepository(context.WithoutCancel(ctx), c.team, repo)
		} else {
			err = repo_service.RemoveRepositoryFromTeam(context.WithoutCancel(ctx), c.team, repo.ID)
		}
		if err != nil {
			return fmt.Errorf("churn %s: %w", repo.FullName(), err)
		}
		if !grant {
			c.mu.Lock()
			c.events[repo.ID] = append(c.events[repo.ID], churnEvent{at: time.Now(), readable: false})
			c.mu.Unlock()
		}
		c.mu.Lock()
		c.count++
		c.mu.Unlock()
	}
}

// The search kinds and their share of the mix.
const (
	kindLiteral      = "literal"       // one word, exact, instance-wide
	kindUnion        = "union"         // two words, any of them, instance-wide
	kindFuzzy        = "fuzzy"         // a misspelled word, instance-wide (zoekt treats fuzzy as union)
	kindRegex        = "regex"         // a regex with a literal, instance-wide (zoekt only)
	kindRegexRefused = "regex-refused" // a regex without a literal, instance-wide: refused past MaxRegexRepos (zoekt only)
	kindRepo         = "repo"          // one repository's token, as the repository page searches
	kindOwner        = "owner"         // an owner's token over that owner's repositories, as the profile page searches
	kindInstance     = "instance"      // the token in every README, instance-wide, page 1 or 2
)

var kindWeights = []struct {
	kind   string
	weight int
}{{kindLiteral, 30}, {kindUnion, 10}, {kindFuzzy, 10}, {kindRegex, 10}, {kindRegexRefused, 5}, {kindRepo, 15}, {kindOwner, 15}, {kindInstance, 5}}

type outcome int

const (
	outOK      outcome = iota
	outBusy            // ErrSearchBusy
	outRefused         // ErrRegexTooBroad (or another invalid query)
	outDenied          // per-repository search the user may not read: the page refuses before searching
	outError
)

type sample struct {
	kind, user string
	took       time.Duration
	out        outcome
	results    int
	leaks      int
	failures   []string // wrong answers other than leaks
}

func runLoad(ctx context.Context, t *testing.T, in *instance, rep *report) {
	regex := code_indexer.SupportsRegex()
	vocab := newVocabulary(*flagSeed, 4000)
	loadCtx, cancel := context.WithTimeout(ctx, *flagDuration)
	defer cancel()

	churnErr := make(chan error, 1)
	if *flagChurn > 0 && len(in.churn.repos) > 0 {
		go func() { churnErr <- in.churn.run(loadCtx, *flagChurn) }()
	} else {
		churnErr <- nil
	}

	samples := make(chan sample, 1024)
	var wg sync.WaitGroup
	for w := range *flagConcurrency {
		wg.Go(func() {
			r := vocab.draw(newRand(*flagSeed, 1+w))
			for loadCtx.Err() == nil {
				kind := pickKind(r.Rand, regex)
				s := in.users[r.Intn(len(in.users))]
				samples <- searchOnce(cache.WithCacheContext(ctx), in, s, kind, r) // one request's cache, as the middleware gives it
			}
		})
	}
	go func() { wg.Wait(); close(samples) }()
	start := time.Now()
	var all []sample
	for s := range samples {
		all = append(all, s)
	}
	rep.LoadSeconds = time.Since(start).Seconds()
	require.NoError(t, <-churnErr)
	rep.PermissionChanges = in.churn.count
	rep.summarize(all)
}

func pickKind(r *rand.Rand, regex bool) string {
	for {
		sum := 0
		for _, k := range kindWeights {
			sum += k.weight
		}
		n := r.Intn(sum)
		for _, k := range kindWeights {
			if n -= k.weight; n < 0 {
				if !regex && (k.kind == kindRegex || k.kind == kindRegexRefused) {
					break
				}
				return k.kind
			}
		}
	}
}

func misspell(r *rand.Rand, w string) string {
	i := r.Intn(len(w))
	return w[:i] + w[i+1:]
}

// searchOnce runs one search as s and checks the answer against the harness's ground truth.
func searchOnce(ctx context.Context, in *instance, s *searcher, kind string, r *words) sample {
	sm := sample{kind: kind, user: s.name}
	opts := &code_indexer.SearchOptions{Mode: code_indexer.SearchModeExact, Paginator: &db.ListOptions{Page: 1, PageSize: setting.UI.RepoSearchPagingNum}}
	ownerID, wantTotal := int64(0), -1
	switch kind {
	case kindLiteral:
		opts.Keyword = r.pick()
	case kindUnion:
		opts.Keyword, opts.Mode = r.pick()+" "+r.pick(), code_indexer.SearchModeUnion
	case kindFuzzy:
		opts.Keyword, opts.Mode = misspell(r.Rand, r.pick()), code_indexer.SearchModeFuzzy
	case kindRegex:
		opts.Keyword, opts.Mode = r.pick()+`[A-Z]\w+`, code_indexer.SearchModeRegex
	case kindRegexRefused:
		opts.Keyword, opts.Mode = `[a-z]+[A-Z][a-z]`, code_indexer.SearchModeRegex
	case kindInstance:
		opts.Keyword = corpusToken
		if r.Intn(2) == 1 {
			opts.Paginator = &db.ListOptions{Page: 2, PageSize: setting.UI.RepoSearchPagingNum}
		}
		wantTotal = 0 // the README of every repository the searcher reads
		for _, repo := range in.repos {
			if in.churn.churned(s, repo.ID) {
				wantTotal = -1 // the cached set may lag behind the churn: totals may count it (readableTTL)
				break
			}
			if s.mayRead(repo.ID) {
				wantTotal++
			}
		}
	case kindOwner:
		n := r.Intn(len(in.orgs) + 1)
		opts.Keyword = ownerToken(n)
		if n < len(in.orgs) {
			ownerID = in.orgs[n].ID
		} else {
			ownerID = in.solo.ID
		}
		wantTotal = 0 // the README of every repository of the owner the searcher reads
		for i, repo := range in.repos {
			if in.ownerOf[i] == n {
				if in.churn.churned(s, repo.ID) {
					wantTotal = -1 // the cached set may lag behind the churn: totals may count it (readableTTL)
					break
				}
				if s.mayRead(repo.ID) {
					wantTotal++
				}
			}
		}
	case kindRepo:
		return searchRepo(ctx, in, s, r, sm)
	}

	start := time.Now()
	total, results, langs, repos, err := codesearch.Search(ctx, s.doer, ownerID, s.reducer, opts)
	end := time.Now()
	sm.took = end.Sub(start)
	if !classify(&sm, err) {
		switch {
		case sm.out != outRefused:
		case kind != kindRegexRefused:
			sm.failures = append(sm.failures, kind+" search refused as too broad")
		case !refusalExpected(in, s):
			sm.failures = append(sm.failures, "regex refused for a set of at most MaxRegexRepos")
		}
		return sm
	}
	if kind == kindRegexRefused && refusalExpected(in, s) {
		sm.failures = append(sm.failures, "regex without a literal searched over more than MaxRegexRepos")
	}
	sm.results = len(results)
	for _, res := range results {
		if !mayReadDuring(in, s, res.RepoID, start, end) || repos[res.RepoID] == nil {
			sm.leaks++
		}
		if ownerID != 0 && (repos[res.RepoID] == nil || repos[res.RepoID].OwnerID != ownerID) {
			sm.failures = append(sm.failures, "owner search returned another owner's repository")
		}
	}
	if wantTotal >= 0 {
		if total != wantTotal {
			sm.failures = append(sm.failures, fmt.Sprintf("%s search total %d, want %d", kind, total, wantTotal))
		}
		pageSize := setting.UI.RepoSearchPagingNum
		skipped := (opts.Paginator.(*db.ListOptions).Page - 1) * pageSize
		// every hit is a README, so the language counts are Markdown × total; zoekt counts only the files up to the
		// page shown (MaxDocDisplayCount = skip+take), not every match
		wantLang := wantTotal
		if *flagIndexer == "zoekt" {
			wantLang = min(wantTotal, skipped+pageSize)
		}
		if wantLang > 0 && (len(langs) != 1 || langs[0].Language != "Markdown" || langs[0].Count != wantLang) ||
			wantLang == 0 && len(langs) != 0 {
			sm.failures = append(sm.failures, kind+" search language counts don't match its total")
		}
		if want := min(pageSize, max(0, wantTotal-skipped)); len(results) != want {
			sm.failures = append(sm.failures, fmt.Sprintf("%s search page %d holds %d results, want %d", kind, skipped/pageSize+1, len(results), want))
		}
	}
	return sm
}

// refusalExpected tells if a literal-less regex must be refused for s; a set the churn moves across the limit
// counts either way.
func refusalExpected(in *instance, s *searcher) bool {
	n := len(in.repos)
	if !s.all {
		n = len(s.readable)
	}
	if s.name == in.churn.user && n <= code_indexer.MaxRegexRepos && n+len(in.churn.repos) > code_indexer.MaxRegexRepos {
		return false
	}
	return n > code_indexer.MaxRegexRepos
}

func mayReadDuring(in *instance, s *searcher, id int64, start, end time.Time) bool {
	if in.churn.churned(s, id) {
		return in.churn.readableDuring(id, start, end)
	}
	_, synthetic := in.byID[id]
	return synthetic && s.mayRead(id)
}

// searchRepo searches one repository as its search page does: the permission check of the page, then the engine
// over that repository alone. The repository is any of them, so many picks are repositories s may not read.
func searchRepo(ctx context.Context, in *instance, s *searcher, r *words, sm sample) sample {
	i := r.Intn(len(in.repos))
	repo := in.repos[i]
	start := time.Now()
	var perm access_model.Permission
	var err error
	if s.reducer == nil {
		perm, err = access_model.GetUserRepoPermission(ctx, repo, s.doer)
	} else {
		perm, err = access_model.GetUserRepoPermissionWithReducer(ctx, repo, s.doer, s.reducer)
	}
	if err != nil {
		sm.took, sm.out = time.Since(start), outError
		return sm
	}
	if !perm.CanRead(unit.TypeCode) {
		sm.took, sm.out = time.Since(start), outDenied
		if !in.churn.churned(s, repo.ID) && s.mayRead(repo.ID) {
			sm.failures = append(sm.failures, "repository page refused a readable repository")
		}
		return sm
	}
	total, results, _, err := code_indexer.PerformSearch(ctx, &code_indexer.SearchOptions{RepoIDs: []int64{repo.ID}, Keyword: repoToken(i), Mode: code_indexer.SearchModeExact, Paginator: &db.ListOptions{Page: 1, PageSize: setting.UI.RepoSearchPagingNum}})
	end := time.Now()
	sm.took = end.Sub(start)
	if !mayReadDuring(in, s, repo.ID, start, end) {
		sm.leaks++ // the page let s in
	}
	if !classify(&sm, err) {
		if sm.out == outRefused {
			sm.failures = append(sm.failures, "repository search refused as too broad")
		}
		return sm
	}
	sm.results = len(results)
	for _, res := range results {
		if res.RepoID != repo.ID {
			sm.leaks++
		}
	}
	if total != 1 {
		sm.failures = append(sm.failures, fmt.Sprintf("repository token found %d times, want 1", total))
	}
	return sm
}

// classify sets the outcome of err and tells if the search answered.
func classify(sm *sample, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, code_indexer.ErrSearchBusy):
		sm.out = outBusy
	case errors.Is(err, code_indexer.ErrRegexTooBroad):
		sm.out = outRefused
	default:
		sm.out = outError
		sm.failures = append(sm.failures, "error: "+err.Error())
	}
	return false
}

type report struct {
	Indexer           string          `json:"indexer"`
	Seed              int64           `json:"seed"`
	CPUs              int             `json:"cpus"`
	Repos             int             `json:"repositories"`
	Orgs              int             `json:"organizations"`
	Private           int             `json:"private"`
	Files             int             `json:"files"`
	SourceBytes       int64           `json:"source_bytes"`
	SetupSeconds      float64         `json:"setup_seconds"`
	IndexWorkers      int             `json:"index_workers"`
	IndexSeconds      float64         `json:"index_seconds"`
	ReadyAfterSeconds float64         `json:"ready_after_seconds"`
	IndexBytes        int64           `json:"index_bytes"`
	DBBytes           int64           `json:"database_bytes"`
	IndexRatio        float64         `json:"index_to_source"`
	Readable          []readableCount `json:"readable"`
	Concurrency       int             `json:"concurrency"`
	Slots             int             `json:"search_slots"`
	LoadSeconds       float64         `json:"load_seconds"`
	PermissionChanges int             `json:"permission_changes"`
	Searches          int             `json:"searches"`
	PerSecond         float64         `json:"searches_per_second"`
	Leaks             int             `json:"leaks"`
	FailureCounts     map[string]int  `json:"failures"`
	ByKind            []stats         `json:"by_kind"`
	ByUser            []stats         `json:"by_user"`
	Total             stats           `json:"total"`
}

type readableCount struct {
	User  string `json:"user"`
	Repos int    `json:"repositories"`
}

type stats struct {
	Name    string `json:"name"`
	N       int    `json:"n"`
	OK      int    `json:"ok"`
	Busy    int    `json:"busy"`
	Refused int    `json:"refused"`
	Denied  int    `json:"denied"`
	Errors  int    `json:"errors"`
	Results int    `json:"results"`
	// latency of the answered (ok) searches
	P50ms float64 `json:"p50_ms"`
	P95ms float64 `json:"p95_ms"`
	P99ms float64 `json:"p99_ms"`
	MaxMs float64 `json:"max_ms"`
}

func (r *report) Failures() (n int) {
	for _, c := range r.FailureCounts {
		n += c
	}
	return n
}

func (r *report) summarize(all []sample) {
	r.Searches = len(all)
	r.PerSecond = float64(len(all)) / r.LoadSeconds
	r.IndexRatio = float64(r.IndexBytes) / float64(r.SourceBytes)
	r.FailureCounts = map[string]int{}
	byKind, byUser := map[string][]sample{}, map[string][]sample{}
	for _, s := range all {
		r.Leaks += s.leaks
		for _, f := range s.failures {
			r.FailureCounts[f]++
		}
		byKind[s.kind] = append(byKind[s.kind], s)
		byUser[s.user] = append(byUser[s.user], s)
	}
	for _, k := range kindWeights {
		if len(byKind[k.kind]) > 0 {
			r.ByKind = append(r.ByKind, statsOf(k.kind, byKind[k.kind]))
		}
	}
	for _, u := range []string{"few", "most", "admin", "anonymous", "token"} {
		r.ByUser = append(r.ByUser, statsOf(u, byUser[u]))
	}
	r.Total = statsOf("all", all)
}

func statsOf(name string, ss []sample) stats {
	st := stats{Name: name, N: len(ss)}
	took := make([]time.Duration, 0, len(ss))
	for _, s := range ss {
		switch s.out {
		case outOK:
			st.OK++
		case outBusy:
			st.Busy++
		case outRefused:
			st.Refused++
		case outDenied:
			st.Denied++
		case outError:
			st.Errors++
		}
		st.Results += s.results
		if s.out == outOK {
			took = append(took, s.took) // latency of answered searches only: refusals and busy answers are counted above
		}
	}
	slices.Sort(took)
	pct := func(p float64) float64 {
		if len(took) == 0 {
			return 0
		}
		return float64(took[min(len(took)-1, int(p*float64(len(took))))].Microseconds()) / 1000
	}
	st.P50ms, st.P95ms, st.P99ms, st.MaxMs = pct(0.50), pct(0.95), pct(0.99), pct(1)
	return st
}

func mib(n int64) float64 { return float64(n) / (1 << 20) }

func (r *report) print(t *testing.T) {
	var b strings.Builder
	fmt.Fprintf(&b, "\nCode search load test: %s, seed %d, %d CPUs\n", r.Indexer, r.Seed, r.CPUs)
	fmt.Fprintf(&b, "corpus:  %d repositories (%d private) in %d organizations and one user, %d files, %.1f MiB source (setup %.1f s)\n", r.Repos, r.Private, r.Orgs, r.Files, mib(r.SourceBytes), r.SetupSeconds)
	fmt.Fprintf(&b, "index:   %.1f s with %d workers (%.1f repositories/s), searchable after %.1f s; %.1f MiB on disk, %.2f× the source\n", r.IndexSeconds, r.IndexWorkers, float64(r.Repos)/r.IndexSeconds, r.ReadyAfterSeconds, mib(r.IndexBytes), r.IndexRatio)
	fmt.Fprintf(&b, "database: %.1f MiB in memory (SQLite)\n", mib(r.DBBytes))
	fmt.Fprintf(&b, "readable:")
	for _, c := range r.Readable {
		fmt.Fprintf(&b, " %s %d,", c.User, c.Repos)
	}
	fmt.Fprintf(&b, "\nsearch:  %d searches in %.1f s (%.0f/s), %d at once, %d slots, %d permission changes meanwhile\n", r.Searches, r.LoadSeconds, r.PerSecond, r.Concurrency, r.Slots, r.PermissionChanges)
	table := func(title string, rows []stats) {
		fmt.Fprintf(&b, "\n%-14s %7s %7s %6s %8s %7s %6s %9s %9s %9s %9s\n", title, "n", "ok", "busy", "refused", "denied", "error", "p50 ms", "p95 ms", "p99 ms", "max ms")
		for _, s := range rows {
			fmt.Fprintf(&b, "%-14s %7d %7d %6d %8d %7d %6d %9.1f %9.1f %9.1f %9.1f\n", s.Name, s.N, s.OK, s.Busy, s.Refused, s.Denied, s.Errors, s.P50ms, s.P95ms, s.P99ms, s.MaxMs)
		}
	}
	table("kind", append(slices.Clip(r.ByKind), r.Total))
	table("user", r.ByUser)
	fmt.Fprintf(&b, "\nleaks: %d, wrong answers: %d\n", r.Leaks, r.Failures())
	for f, n := range r.FailureCounts {
		fmt.Fprintf(&b, "  %d× %s\n", n, f)
	}
	fmt.Fprintln(os.Stdout, b.String())
	out, err := json.MarshalIndent(r, "", "  ")
	require.NoError(t, err)
	fmt.Fprintln(os.Stdout, string(out))
}

func (r *report) writeJSON(t *testing.T, path string) {
	out, err := json.MarshalIndent(r, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, out, 0o644))
}
