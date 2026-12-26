// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build loadtest

// Package codesearch is the code search load test (#657): it builds an instance of synthetic repositories with real
// users, organizations, teams and collaborators, indexes it with the configured indexer and searches it as several
// users at once through services/codesearch, the path of the explore, owner and API searches. See the "Load test"
// section of docs/code-search.md.
//
//	go test -tags 'sqlite sqlite_unlock_notify loadtest' ./tests/loadtest/codesearch -run TestCodeSearchLoad -v -timeout 0 -args -loadtest.repos=200
package codesearch

import (
	"context"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forgejo.org/models"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	code_indexer "forgejo.org/modules/indexer/code"
	"forgejo.org/modules/optional"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/services/authz"
	"forgejo.org/services/codesearch"
	org_service "forgejo.org/services/org"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/require"
)

var (
	flagRepos        = flag.Int("loadtest.repos", 200, "synthetic repositories")
	flagOrgs         = flag.Int("loadtest.orgs", 0, "organizations (0: one per 40 repositories, at least 3)")
	flagFiles        = flag.Int("loadtest.files", 40, "average files per repository (log-normal)")
	flagPrivate      = flag.Float64("loadtest.private", 0.75, "share of private repositories")
	flagSeed         = flag.Int64("loadtest.seed", 1, "seed of the corpus and the query mix")
	flagIndexer      = flag.String("loadtest.indexer", "zoekt", "indexer: zoekt or bleve")
	flagIndexWorkers = flag.Int("loadtest.index-workers", runtime.GOMAXPROCS(0), "repositories indexed at once")
	flagConcurrency  = flag.Int("loadtest.concurrency", 4*runtime.GOMAXPROCS(0), "searches sent at once")
	flagDuration     = flag.Duration("loadtest.duration", time.Minute, "how long to search")
	flagChurn        = flag.Duration("loadtest.churn", 200*time.Millisecond, "interval of the permission changes during the search phase (0: none)")
	flagJSON         = flag.String("loadtest.json", "", "file to write the JSON report to")
)

func TestMain(m *testing.M) {
	unittest.MainTest(m, &unittest.TestOptions{FixtureFiles: []string{""}}) // no fixtures: every repository is the harness's
}

// instance is what the harness built, with its own record of who may read what: the ground truth every result is
// checked against, independent of the permission code under test.
type instance struct {
	owner   *user_model.User
	orgs    []*organization.Organization
	solo    *user_model.User // owner of the personal repositories
	repos   []*repo_model.Repository
	byID    map[int64]int // repository ID → index in repos
	ownerOf []int         // index in repos → owner token number (orgs first, then solo)
	users   []*searcher
	churn   *churnState
	files   int
	source  int64
}

type searcher struct {
	name     string
	doer     *user_model.User           // nil: anonymous
	readable map[int64]bool             // ground truth, outside the churned repositories
	all      bool                       // site admin: every repository
	reducer  authz.AuthorizationReducer // a token's narrowing, as the API passes it; nil for the web
}

func (s *searcher) mayRead(id int64) bool { return s.all || s.readable[id] }

func TestCodeSearchLoad(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := audit_model.WithSystem(context.Background(), "loadtest")

	defer test.MockVariableValue(&setting.Indexer.RepoIndexerEnabled, true)()
	defer test.MockVariableValue(&setting.Indexer.RepoType, *flagIndexer)()
	defer test.MockVariableValue(&setting.Indexer.RepoPath, filepath.Join(setting.AppDataPath, "indexers", *flagIndexer))()
	cfg, err := setting.NewConfigProviderFromData("[queue.code_indexer]\nTYPE = immediate\n")
	require.NoError(t, err)
	defer test.MockVariableValue(&setting.CfgProvider, cfg)() // index runs in the caller: the harness times it and runs index-workers at once
	code_indexer.Init()
	require.Eventually(t, func() bool { return code_indexer.IsAvailable(ctx) }, time.Minute, 100*time.Millisecond, "indexer not available")

	rep := &report{Indexer: *flagIndexer, Seed: *flagSeed, Repos: *flagRepos, Concurrency: *flagConcurrency, Slots: 2 * runtime.GOMAXPROCS(0), CPUs: runtime.GOMAXPROCS(0)}
	start := time.Now()
	in := build(ctx, t)
	rep.SetupSeconds = time.Since(start).Seconds()
	rep.Orgs, rep.Files, rep.SourceBytes = len(in.orgs), in.files, in.source
	for _, r := range in.repos {
		if r.IsPrivate {
			rep.Private++
		}
	}

	start = time.Now()
	indexAll(t, in)
	rep.IndexSeconds = time.Since(start).Seconds()
	rep.IndexWorkers = *flagIndexWorkers
	rep.IndexBytes = dirSize(t, setting.Indexer.RepoPath)
	// the test database is in memory (unittest.CreateTestEngine): its size is RAM the harness needs
	_, err = db.GetEngine(ctx).SQL("SELECT page_count * page_size FROM pragma_page_count(), pragma_page_size()").Get(&rep.DBBytes)
	require.NoError(t, err)
	waitSearchable(t, in)
	rep.ReadyAfterSeconds = time.Since(start).Seconds()

	// the harness's ground truth and the permission code agree before the load starts, or the leak check is moot
	codesearch.ReadableCache.Purge()
	for _, s := range in.users {
		ids, err := codesearch.ReadableRepoIDs(ctx, s.doer, 0, s.reducer)
		require.NoError(t, err)
		want := make([]int64, 0, len(in.repos))
		for _, r := range in.repos {
			if s.mayRead(r.ID) || in.churn.readableNow(s, r.ID) {
				want = append(want, r.ID)
			}
		}
		slices.Sort(ids)
		slices.Sort(want)
		require.Equal(t, want, ids, "readable set of %s", s.name)
		rep.Readable = append(rep.Readable, readableCount{User: s.name, Repos: len(ids)})
	}

	runLoad(ctx, t, in, rep)
	rep.print(t)
	if *flagJSON != "" {
		rep.writeJSON(t, *flagJSON)
	}
	require.Zero(t, rep.Leaks, "results the searcher can't read")
	require.Zero(t, rep.Failures(), "wrong answers, see the report")
}

// build creates the users, organizations, teams and repositories:
//   - "few" reads the public repositories, those of one small team and two collaborations, and the churned ones
//     while they are granted;
//   - "most" reads every repository of every organization but the last, through teams that include all of them;
//   - "admin" is a site admin; "anonymous" is signed out and reads the public repositories only;
//   - "token" is "most" through a public-only token: the public repositories only.
func build(ctx context.Context, t *testing.T) *instance {
	newUser := func(name string, admin bool) *user_model.User {
		u := &user_model.User{Name: name, Email: name + "@example.com", Passwd: "password", IsAdmin: admin}
		require.NoError(t, user_model.CreateUser(ctx, u, &user_model.CreateUserOverwriteOptions{AllowCreateOrganization: optional.Some(true), IsActive: optional.Some(true)}))
		return u
	}
	newTeam := func(org *organization.Organization, name string, all bool, members ...*user_model.User) *organization.Team {
		team := &organization.Team{
			OrgID: org.ID, Name: name, AccessMode: perm.AccessModeRead, IncludesAllRepositories: all,
			Units: []*organization.TeamUnit{{OrgID: org.ID, Type: unit.TypeCode, AccessMode: perm.AccessModeRead}},
		}
		require.NoError(t, models.NewTeam(ctx, team))
		for _, m := range members {
			require.NoError(t, models.AddTeamMemberByCooptation(ctx, team, m.ID, org.ID))
		}
		return team
	}

	in := &instance{byID: map[int64]int{}}
	in.owner = newUser("ltowner", false)
	in.solo = newUser("ltsolo", false)
	few, most, admin := newUser("ltfew", false), newUser("ltmost", false), newUser("ltadmin", true)
	nOrgs := *flagOrgs
	if nOrgs <= 0 {
		nOrgs = max(3, *flagRepos/40)
	}
	for i := range nOrgs {
		org := &organization.Organization{Name: fmt.Sprintf("ltorg%03d", i)}
		require.NoError(t, organization.CreateOrganization(ctx, org, in.owner))
		in.orgs = append(in.orgs, org)
		if i < nOrgs-1 {
			newTeam(org, "readers", true, most)
		}
	}

	// repositories: a tenth personal, the rest spread over the organizations
	vocab := newVocabulary(*flagSeed, 4000)
	r := newRand(*flagSeed, 0)
	var mu sync.Mutex
	type planned struct {
		i, ownerNum int
		owner       *user_model.User
		private     bool
	}
	plan := make([]planned, *flagRepos)
	for i := range plan {
		p := planned{i: i, private: r.Float64() < *flagPrivate}
		if i%10 == 9 {
			p.owner, p.ownerNum = in.solo, nOrgs
		} else {
			p.ownerNum = i % nOrgs
			p.owner = in.orgs[p.ownerNum].AsUser()
		}
		plan[i] = p
	}
	in.repos = make([]*repo_model.Repository, len(plan))
	in.ownerOf = make([]int, len(plan))
	require.NoError(t, parallel(len(plan), func(k int) error {
		p := plan[k]
		doer := in.owner
		if p.owner == in.solo {
			doer = in.solo
		}
		repo, err := repo_service.CreateRepositoryDirectly(ctx, doer, p.owner, repo_service.CreateRepoOptions{Name: fmt.Sprintf("lt%05d", p.i), DefaultBranch: "main", IsPrivate: p.private})
		if err != nil {
			return err
		}
		files := generateRepo(*flagSeed, p.i, p.ownerNum, *flagFiles, vocab)
		if err := writeGitRepo(ctx, repo.RepoPath(), "main", files); err != nil {
			return err
		}
		repo.IsEmpty = false
		if err := repo_model.UpdateRepositoryCols(ctx, repo, "is_empty"); err != nil {
			return err
		}
		var size int64
		for _, f := range files {
			size += int64(len(f.data))
		}
		mu.Lock()
		in.repos[p.i], in.ownerOf[p.i] = repo, p.ownerNum
		in.files += len(files)
		in.source += size
		mu.Unlock()
		return nil
	}))
	for i, repo := range in.repos {
		in.byID[repo.ID] = i
	}

	// "few": a team of the first organization with its first three private repositories, two collaborations on
	// private personal repositories, and the churned team in the last organization (which "most" doesn't read)
	public := map[int64]bool{}
	for _, repo := range in.repos {
		if !repo.IsPrivate {
			public[repo.ID] = true
		}
	}
	fewSet := maps.Clone(public)
	fewTeam := newTeam(in.orgs[0], "few", false, few)
	churnTeam := newTeam(in.orgs[nOrgs-1], "churn", false, few)
	in.churn = &churnState{team: churnTeam, user: "few", events: map[int64][]churnEvent{}}
	var teamRepos, collabs int
	for i, repo := range in.repos {
		if !repo.IsPrivate {
			continue
		}
		switch {
		case in.ownerOf[i] == 0 && teamRepos < 3:
			require.NoError(t, org_service.TeamAddRepository(ctx, fewTeam, repo))
			fewSet[repo.ID] = true
			teamRepos++
		case in.ownerOf[i] == nOrgs && collabs < 2:
			require.NoError(t, repo_module.AddCollaborator(ctx, repo, few, perm.AccessModeRead))
			fewSet[repo.ID] = true
			collabs++
		case in.ownerOf[i] == nOrgs-1 && len(in.churn.repos) < 5:
			require.NoError(t, org_service.TeamAddRepository(ctx, churnTeam, repo))
			in.churn.repos = append(in.churn.repos, repo)
			in.churn.events[repo.ID] = []churnEvent{{at: time.Time{}, readable: true}}
		}
	}
	mostSet := maps.Clone(public)
	for i, repo := range in.repos {
		if in.ownerOf[i] < nOrgs-1 {
			mostSet[repo.ID] = true
		}
	}
	in.users = []*searcher{
		{name: "few", doer: few, readable: fewSet},
		{name: "most", doer: most, readable: mostSet},
		{name: "admin", doer: admin, all: true},
		{name: "anonymous", readable: public},
		{name: "token", doer: most, readable: public, reducer: &authz.PublicReposAuthorizationReducer{}}, // a public-only token of "most"
	}
	return in
}

// parallel runs do(0..n-1) on index-workers goroutines and returns the first error.
func parallel(n int, do func(k int) error) error {
	var next atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, *flagIndexWorkers)
	for range *flagIndexWorkers {
		wg.Go(func() {
			for k := int(next.Add(1)) - 1; k < n; k = int(next.Add(1)) - 1 {
				if err := do(k); err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	return <-errs
}

// indexAll indexes every repository through the code_indexer queue (immediate: the push runs the index), with
// index-workers at once, and checks that each one ended indexed at its commit.
func indexAll(t *testing.T, in *instance) {
	require.NoError(t, parallel(len(in.repos), func(k int) error {
		code_indexer.UpdateRepoIndexer(in.repos[k])
		return nil
	}))
	for _, repo := range in.repos {
		status, err := repo_model.GetIndexerStatus(db.DefaultContext, repo, repo_model.RepoIndexerTypeCode)
		require.NoError(t, err)
		require.NotEmpty(t, status.CommitSha, "%s not indexed", repo.FullName())
	}
}

// waitSearchable waits until the index answers for every repository (zoekt loads new shards asynchronously).
func waitSearchable(t *testing.T, in *instance) {
	ids := make([]int64, len(in.repos))
	for i, r := range in.repos {
		ids[i] = r.ID
	}
	require.Eventually(t, func() bool {
		total, _, _, err := code_indexer.PerformSearch(db.DefaultContext, &code_indexer.SearchOptions{RepoIDs: ids, Keyword: corpusToken, Mode: code_indexer.SearchModeExact, Paginator: &db.ListOptions{Page: 1, PageSize: 1}})
		return err == nil && total == len(ids)
	}, 5*time.Minute, 250*time.Millisecond, "index not searchable for every repository")
}

func dirSize(t *testing.T, dir string) int64 {
	var size int64
	require.NoError(t, filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err == nil {
			size += info.Size()
		}
		return err
	}))
	return size
}
