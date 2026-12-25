// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package backup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	backup_model "forgejo.org/models/backup"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/storage/storagetest"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var day0 = time.Date(2026, 5, 4, 3, 0, 0, 0, time.UTC)

func at(day int) time.Time { return day0.Add(time.Duration(day) * 24 * time.Hour) }

// setup gives the test local bundles, an S3 profile "s3" on a fake server and an actor for the audit log.
func setup(t *testing.T) (context.Context, *storagetest.Server) {
	t.Helper()
	require.NoError(t, unittest.PrepareTestDatabase())
	bundles, err := storage.NewStorage(setting.LocalStorageType, &setting.Storage{Path: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(test.MockVariableValue(&storage.Backups, bundles))
	t.Cleanup(test.MockVariableValue(&setting.Backups.Enabled, true))
	srv := storagetest.NewServer(t)
	t.Cleanup(test.MockVariableValue(&setting.BackupProfiles, map[string]*setting.Storage{
		"s3": srv.Storage("backups", ""), "other": srv.Storage("other", ""),
	}))
	timeutil.MockSet(day0)
	t.Cleanup(timeutil.MockUnset)
	return audit_model.WithSystem(t.Context(), "test"), srv
}

// commit adds a commit to the default branch of a fixture repository.
func commit(t *testing.T, repo *repo_model.Repository, msg string) {
	t.Helper()
	run := func(args ...string) string {
		stdout, stderr, err := git.NewCommand(t.Context()).AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{
			Dir: repo.RepoPath(), Env: []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com"},
		})
		require.NoError(t, err, stderr)
		return strings.TrimSpace(stdout)
	}
	ref := "refs/heads/" + repo.DefaultBranch
	head := run("rev-parse", ref)
	run("update-ref", ref, run("commit-tree", head+"^{tree}", "-p", head, "-m", msg))
}

func readCatalog(t *testing.T, srv *storagetest.Server, bucket, key string) Catalog {
	t.Helper()
	obj := srv.Object(bucket, key)
	require.NotNil(t, obj, key)
	assert.Empty(t, obj.StorageClass, "the catalog is in the account's default tier, which is online")
	var c Catalog
	require.NoError(t, json.Unmarshal(obj.Data, &c))
	return c
}

// key is where an object of the policy is in the fake S3 bucket.
func key(p *backup_model.Policy, rest string) string {
	return path.Join(p.Prefix, fmt.Sprintf("p%d", p.ID), rest)
}

func runAt(ctx context.Context, t *testing.T, p *backup_model.Policy, day int) *backup_model.Run {
	t.Helper()
	timeutil.MockSet(at(day))
	run, err := Run(ctx, p.ID, TriggerManual)
	require.NoError(t, err)
	return run
}

func TestRunUploadsOnlyNewBundles(t *testing.T) {
	ctx, srv := setup(t)
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	p, err := CreatePolicy(ctx, PolicyOptions{
		Name: "nightly", Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "s3", Prefix: "/gitdepo/nightly/",
		Tier: "GLACIER", KeepRuns: 10, Enabled: true,
	})
	require.NoError(t, err)
	assert.Equal(t, "gitdepo/nightly", p.Prefix)
	unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "admin.backup_policy.created", TargetID: p.ID})

	// first run: the full bundle, in the policy's tier
	run1 := runAt(ctx, t, p, 0)
	assert.Equal(t, backup_model.RunSucceeded, run1.Status)
	assert.Equal(t, 1, run1.ReposOK)
	assert.Equal(t, 1, run1.ObjectsSent)
	full, err := repo_model.GetLatestRepoBundle(ctx, repo.ID)
	require.NoError(t, err)
	fullKey := fmt.Sprintf("gitdepo/nightly/p%d/repos/1/chain-%d/full-%d.bundle", p.ID, full.ID, full.ID)
	assert.Equal(t, []string{key(p, "catalog/runs/"+fmt.Sprint(run1.ID)+".json"), fullKey}, srv.Keys("backups"))
	assert.Equal(t, "GLACIER", srv.Object("backups", fullKey).StorageClass)
	assert.Len(t, srv.Object("backups", fullKey).Data, int(full.Size))
	c := readCatalog(t, srv, "backups", key(p, run1.Catalog))
	assert.Equal(t, CatalogFormat, c.Format)
	assert.Equal(t, backup_model.RunSucceeded, c.Run.Status)
	require.Len(t, c.Repos, 1)
	assert.Equal(t, "user2/repo1", c.Repos[0].Name)
	assert.Equal(t, full.Refs, c.Repos[0].Refs)
	assert.Equal(t, []CatalogObject{{Key: fmt.Sprintf("repos/1/chain-%d/full-%d.bundle", full.ID, full.ID), BundleID: full.ID, SHA256: full.SHA256, Size: full.Size, Tier: "GLACIER"}}, c.Repos[0].Objects)
	assert.Positive(t, run1.BytesUploaded)

	// unchanged: only the catalog is uploaded
	run2 := runAt(ctx, t, p, 1)
	assert.Equal(t, backup_model.RunSucceeded, run2.Status)
	assert.Zero(t, run2.ObjectsSent)
	c2 := readCatalog(t, srv, "backups", key(p, run2.Catalog))
	assert.EqualValues(t, len(srv.Object("backups", key(p, run2.Catalog)).Data), run2.BytesUploaded)
	assert.Equal(t, c.Repos, c2.Repos)

	// a change: only the incremental bundle is uploaded
	commit(t, repo, "new")
	run3 := runAt(ctx, t, p, 2)
	assert.Equal(t, 1, run3.ObjectsSent)
	inc, err := repo_model.GetLatestRepoBundle(ctx, repo.ID)
	require.NoError(t, err)
	require.Equal(t, full.ID, inc.FullID)
	c3 := readCatalog(t, srv, "backups", key(p, run3.Catalog))
	require.Len(t, c3.Repos[0].Objects, 2)
	assert.Equal(t, fmt.Sprintf("repos/1/chain-%d/inc-%d.bundle", full.ID, inc.ID), c3.Repos[0].Objects[1].Key)
	assert.Equal(t, inc.Refs, c3.Repos[0].Refs)
	assert.Equal(t, inc.ID, c3.Repos[0].BundleID)
	assert.Equal(t, "GLACIER", srv.Object("backups", key(p, c3.Repos[0].Objects[1].Key)).StorageClass)
	assert.Len(t, srv.Keys("backups"), 5) // two bundles, three catalogs

	entry := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "admin.backup_policy.run_finished", TargetID: p.ID, Result: audit_model.ResultSuccess}, fmt.Sprintf("data LIKE '%%\"run_id\":%d,%%'", run3.ID))
	assert.Contains(t, entry.Data, `"objects":1`)
}

func TestRunOrgScope(t *testing.T) {
	ctx, srv := setup(t)
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "org3", Orgs: []string{"org3"}, Schedule: "@daily", Profile: "s3", Tier: "STANDARD_IA", KeepRuns: 5, Enabled: true})
	require.NoError(t, err)
	run1 := runAt(ctx, t, p, 0)
	assert.Equal(t, 1, run1.ReposOK) // repo5; repo3 is being migrated, repo21 is empty
	assert.Equal(t, []int64{5}, repoIDsOf(t, readCatalog(t, srv, "backups", key(p, run1.Catalog))))

	// a repository that joins the organization later is backed up by the next run
	repo3 := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
	repo3.Status = repo_model.RepositoryReady
	require.NoError(t, repo_model.UpdateRepositoryCols(ctx, repo3, "status"))
	run2 := runAt(ctx, t, p, 1)
	assert.Equal(t, 2, run2.ReposOK)
	assert.Equal(t, 1, run2.ObjectsSent) // only repo3's bundle: repo5 is unchanged
	assert.Equal(t, []int64{3, 5}, repoIDsOf(t, readCatalog(t, srv, "backups", key(p, run2.Catalog))))
	assert.Equal(t, "STANDARD_IA", srv.Object("backups", key(p, fmt.Sprintf("repos/3/chain-%d/full-%d.bundle", latestBundle(t, 3), latestBundle(t, 3)))).StorageClass)
}

func repoIDsOf(t *testing.T, c Catalog) []int64 {
	var ids []int64
	for _, r := range c.Repos {
		assert.False(t, r.Failed)
		ids = append(ids, r.RepoID)
	}
	slices.Sort(ids)
	return ids
}

func latestBundle(t *testing.T, repoID int64) int64 {
	b, err := repo_model.GetLatestRepoBundle(t.Context(), repoID)
	require.NoError(t, err)
	return b.ID
}

func TestRunRetention(t *testing.T) {
	ctx, srv := setup(t)
	t.Cleanup(test.MockVariableValue(&setting.Backups.FullInterval, 3*24*time.Hour))
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "short", Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "s3", KeepRuns: 1, Enabled: true})
	require.NoError(t, err)

	run1 := runAt(ctx, t, p, 0)
	chainA := latestBundle(t, 1)
	commit(t, repo, "a")
	run2 := runAt(ctx, t, p, 1)
	// run 1 is past the retention, but run 2 still needs its chain
	unittest.AssertNotExistsBean(t, &backup_model.Run{ID: run1.ID})
	assert.Nil(t, srv.Object("backups", key(p, run1.Catalog)))
	assert.Equal(t, []string{
		key(p, run2.Catalog),
		key(p, fmt.Sprintf("repos/1/chain-%d/full-%d.bundle", chainA, chainA)),
		key(p, fmt.Sprintf("repos/1/chain-%d/inc-%d.bundle", chainA, latestBundle(t, 1))),
	}, srv.Keys("backups"))

	// a failed run doesn't count for keep_runs: run 2 stays the kept completed run
	restore := test.MockVariableValue(&OpenProfile, func(string) (storage.TieredStorage, error) { return nil, util.ErrNotExist })
	failed := runAt(ctx, t, p, 2)
	assert.Equal(t, backup_model.RunFailed, failed.Status)
	assert.Equal(t, []backup_model.RunError{{Reason: "profile"}}, failed.Errors)
	unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "admin.backup_policy.run_finished", TargetID: p.ID, Result: audit_model.ResultFailure})
	restore()
	unittest.AssertExistsAndLoadBean(t, &backup_model.Run{ID: run2.ID})

	// day 3 starts chain B: chain A is needed by no kept run and goes
	commit(t, repo, "b")
	run4 := runAt(ctx, t, p, 3)
	chainB := latestBundle(t, 1)
	require.NotEqual(t, chainA, chainB)
	unittest.AssertNotExistsBean(t, &backup_model.Run{ID: run2.ID})
	unittest.AssertNotExistsBean(t, &backup_model.Run{ID: failed.ID})
	assert.Equal(t, []string{key(p, run4.Catalog), key(p, fmt.Sprintf("repos/1/chain-%d/full-%d.bundle", chainB, chainB))}, srv.Keys("backups"))
	assert.Equal(t, 1, unittest.GetCount(t, &backup_model.Object{PolicyID: p.ID}))
	entry := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "admin.backup_policy.run_finished", TargetID: p.ID}, fmt.Sprintf("data LIKE '%%\"run_id\":%d,%%'", run4.ID))
	assert.Contains(t, entry.Data, `"pruned":{"objects":2,"runs":2}`)
}

// keep_runs counts completed runs only: a failed run in between doesn't push a completed one out.
func TestRunRetentionCountsCompletedRuns(t *testing.T) {
	ctx, srv := setup(t)
	f := flaky(t)
	t.Cleanup(test.MockVariableValue(&setting.Backups.FullInterval, 2*24*time.Hour))
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "two", Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "s3", KeepRuns: 2, Enabled: true})
	require.NoError(t, err)

	done1 := runAt(ctx, t, p, 0)
	require.Equal(t, backup_model.RunSucceeded, done1.Status)
	chainA := latestBundle(t, 1)
	fullA := key(p, fmt.Sprintf("repos/1/chain-%d/full-%d.bundle", chainA, chainA))

	// a run that reaches its target and fails on the catalog
	commit(t, repo, "a")
	f.saveErr = func(path string) error {
		if strings.Contains(path, "/catalog/") {
			return errors.New("refused")
		}
		return nil
	}
	failed := runAt(ctx, t, p, 1)
	require.Equal(t, backup_model.RunFailed, failed.Status)
	assert.Equal(t, "catalog", failed.Errors[0].Reason)
	assert.Equal(t, 1, failed.ObjectsSent)
	f.saveErr = nil

	// day 2 starts chain B, so only the first run needs chain A
	commit(t, repo, "b")
	done2 := runAt(ctx, t, p, 2)
	require.Equal(t, backup_model.RunSucceeded, done2.Status)
	require.NotEqual(t, chainA, latestBundle(t, 1))

	unittest.AssertExistsAndLoadBean(t, &backup_model.Run{ID: done1.ID})
	unittest.AssertExistsAndLoadBean(t, &backup_model.RunRepo{RunID: done1.ID})
	assert.NotNil(t, srv.Object("backups", key(p, done1.Catalog)), "the catalog of the second newest completed run")
	assert.NotNil(t, srv.Object("backups", fullA), "the chain of the second newest completed run")
	unittest.AssertExistsAndLoadBean(t, &backup_model.Object{PolicyID: p.ID, BundleID: chainA})
	unittest.AssertNotExistsBean(t, &backup_model.Run{ID: failed.ID}) // failed runs are kept by age only

	// the next completed run pushes the first one out, with its chain
	commit(t, repo, "c")
	runAt(ctx, t, p, 3)
	unittest.AssertNotExistsBean(t, &backup_model.Run{ID: done1.ID})
	unittest.AssertExistsAndLoadBean(t, &backup_model.Run{ID: done2.ID})
	assert.Nil(t, srv.Object("backups", fullA))
	unittest.AssertNotExistsBean(t, &backup_model.Object{PolicyID: p.ID, ChainID: chainA})
}

func TestRunRefusedWhileRunning(t *testing.T) {
	ctx, _ := setup(t)
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "busy", Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "s3", KeepRuns: 5, KeepDays: 1, Enabled: true})
	require.NoError(t, err)
	ok, _, release, err := globallock.TryLock(ctx, lockKey(p.ID)) // another instance runs it
	require.NoError(t, err)
	require.True(t, ok)
	_, err = Run(ctx, p.ID, TriggerManual)
	require.ErrorIs(t, err, ErrRunning)
	require.ErrorIs(t, DeletePolicy(ctx, p.Name), ErrRunning)
	unittest.AssertNotExistsBean(t, &backup_model.Run{PolicyID: p.ID})
	release()

	// a run left marked running by an instance that stopped is closed by the next one
	require.NoError(t, backup_model.InsertRun(ctx, &backup_model.Run{PolicyID: p.ID, Status: backup_model.RunRunning, StartedUnix: timeutil.TimeStampNow()}))
	run, err := Run(ctx, p.ID, TriggerManual)
	require.NoError(t, err)
	assert.Equal(t, backup_model.RunSucceeded, run.Status)
	stale := unittest.AssertExistsAndLoadBean(t, &backup_model.Run{PolicyID: p.ID, Status: backup_model.RunFailed})
	assert.Equal(t, []backup_model.RunError{{Reason: "interrupted"}}, stale.Errors)
}

func TestStartDue(t *testing.T) {
	ctx, _ := setup(t)
	var started []int64
	t.Cleanup(test.MockVariableValue(&StartRun, func(id int64) error { started = append(started, id); return nil }))
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "hourly", Repos: []string{"user2/repo1"}, Schedule: "0 * * * *", Profile: "s3", Prefix: "on", Enabled: true})
	require.NoError(t, err)
	off, err := CreatePolicy(ctx, PolicyOptions{Name: "off", Repos: []string{"user2/repo1"}, Schedule: "0 * * * *", Profile: "s3", Prefix: "off"})
	require.NoError(t, err)
	assert.Equal(t, timeutil.TimeStamp(day0.Add(time.Hour).Unix()), p.NextRunUnix)

	require.NoError(t, StartDue(ctx))
	assert.Empty(t, started)
	timeutil.MockSet(day0.Add(3*time.Hour + time.Minute)) // ticks were missed: one run
	require.NoError(t, StartDue(ctx))
	require.NoError(t, StartDue(ctx))
	assert.Equal(t, []int64{p.ID}, started)
	p = unittest.AssertExistsAndLoadBean(t, &backup_model.Policy{ID: p.ID})
	assert.Equal(t, timeutil.TimeStamp(day0.Add(4*time.Hour).Unix()), p.NextRunUnix)
	unittest.AssertExistsAndLoadBean(t, &backup_model.Policy{ID: off.ID, Enabled: false})
}

func TestPolicyValidation(t *testing.T) {
	ctx, _ := setup(t)
	valid := PolicyOptions{Name: "p1", Repos: []string{"user2/repo1"}, Orgs: []string{"org3"}, Schedule: "@daily", Profile: "s3", Prefix: "a/b", Tier: "DEEP_ARCHIVE", KeepRuns: 3, Enabled: true}
	for name, change := range map[string]func(o *PolicyOptions){
		"name":         func(o *PolicyOptions) { o.Name = "Bad Name" },
		"profile":      func(o *PolicyOptions) { o.Profile = "missing" },
		"tier":         func(o *PolicyOptions) { o.Tier = "Archive" },
		"schedule":     func(o *PolicyOptions) { o.Schedule = "every day" },
		"prefix":       func(o *PolicyOptions) { o.Prefix = "a/../b" },
		"prefix chars": func(o *PolicyOptions) { o.Prefix = "a b" },
		"retention":    func(o *PolicyOptions) { o.KeepDays = -1 },
		"empty scope":  func(o *PolicyOptions) { o.Repos, o.Orgs = nil, nil },
		"repository":   func(o *PolicyOptions) { o.Repos = []string{"user2/missing"} },
		"organization": func(o *PolicyOptions) { o.Orgs = []string{"user2"} },
	} {
		opts := valid
		change(&opts)
		_, err := CreatePolicy(ctx, opts)
		require.ErrorIs(t, err, util.ErrInvalidArgument, name)
	}
	t.Run("scope size", func(t *testing.T) {
		opts := valid
		opts.Name, opts.Prefix = "big", "big"
		opts.Repos = slices.Repeat([]string{"user2/repo1"}, MaxScope)
		_, err := CreatePolicy(ctx, opts)
		require.ErrorIs(t, err, util.ErrInvalidArgument)
		require.ErrorContains(t, err, "at most 1000")
		opts.Orgs = nil
		_, err = CreatePolicy(ctx, opts)
		require.NoError(t, err)
	})
	t.Run("backups off", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Backups.Enabled, false)()
		_, err := CreatePolicy(ctx, valid)
		require.ErrorIs(t, err, util.ErrInvalidArgument)
	})

	p, err := CreatePolicy(ctx, valid)
	require.NoError(t, err)
	assert.Equal(t, []int64{1}, p.RepoIDs)
	assert.Equal(t, []int64{3}, p.OrgIDs)

	// two policies can't have the same target, also through two profiles naming one bucket
	profiles := maps.Clone(setting.BackupProfiles)
	profiles["same"] = profiles["s3"]
	t.Cleanup(test.MockVariableValue(&setting.BackupProfiles, profiles))
	for _, profile := range []string{"s3", "same"} {
		opts := valid
		opts.Name, opts.Profile = "p2", profile
		_, err := CreatePolicy(ctx, opts)
		require.ErrorIs(t, err, util.ErrInvalidArgument, profile)
	}
	// the same place written another way: default port, case, slashes
	profiles["tls"] = &setting.Storage{Type: setting.MinioStorageType, MinioConfig: setting.MinioStorageConfig{Endpoint: "s3.example.com", Bucket: "b", UseSSL: true, BasePath: "base/"}}
	profiles["tls-port"] = &setting.Storage{Type: setting.MinioStorageType, MinioConfig: setting.MinioStorageConfig{Endpoint: "S3.example.com:443", Bucket: "b", UseSSL: true, BasePath: "/base"}}
	profiles["tls-other-port"] = &setting.Storage{Type: setting.MinioStorageType, MinioConfig: setting.MinioStorageConfig{Endpoint: "s3.example.com:9000", Bucket: "b", UseSSL: true, BasePath: "base"}}
	profiles["az"] = &setting.Storage{Type: setting.AzureBlobStorageType, AzureBlobConfig: setting.AzureBlobStorageConfig{Endpoint: "https://acct.blob.core.windows.net", Container: "c"}}
	profiles["az-port"] = &setting.Storage{Type: setting.AzureBlobStorageType, AzureBlobConfig: setting.AzureBlobStorageConfig{Endpoint: "https://ACCT.blob.core.windows.net:443/", Container: "c"}}
	for _, pair := range [][2]string{{"tls", "tls-port"}, {"az", "az-port"}} {
		opts := valid
		opts.Name, opts.Profile, opts.Tier = "first-"+pair[0], pair[0], ""
		_, err := CreatePolicy(ctx, opts)
		require.NoError(t, err, pair[0])
		opts.Name, opts.Profile = "second-"+pair[0], pair[1]
		_, err = CreatePolicy(ctx, opts)
		require.ErrorIs(t, err, util.ErrInvalidArgument, pair[1])
		require.ErrorContains(t, err, "has the same target")
	}
	other := valid
	other.Name, other.Profile, other.Tier = "other-port", "tls-other-port", ""
	_, err = CreatePolicy(ctx, other)
	require.NoError(t, err)

	// a profile on the storage the instance itself uses is refused
	t.Cleanup(test.MockVariableValue(&setting.LFS.Storage, &setting.Storage{Type: setting.MinioStorageType, MinioConfig: setting.MinioStorageConfig{Endpoint: "s3.example.com:443", Bucket: "primary", UseSSL: true, BasePath: "lfs/"}}))
	profiles["primary"] = &setting.Storage{Type: setting.MinioStorageType, MinioConfig: setting.MinioStorageConfig{Endpoint: "s3.example.com", Bucket: "primary", UseSSL: true, BasePath: "backups/"}}
	own := valid
	own.Name, own.Profile, own.Tier = "own", "primary", ""
	_, err = CreatePolicy(ctx, own)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	require.ErrorContains(t, err, "the storage of [lfs]")

	opts := valid
	opts.Name, opts.Prefix = "p2", "a" // below one another is fine: objects are below the policy's ID
	_, err = CreatePolicy(ctx, opts)
	require.NoError(t, err)
	opts.Name, opts.Profile, opts.Prefix = "p3", "other", "a/b"
	_, err = CreatePolicy(ctx, opts)
	require.NoError(t, err)
	opts.Name = "p1"
	_, err = CreatePolicy(ctx, opts)
	require.ErrorIs(t, err, util.ErrInvalidArgument, "name taken")

	// update: profile and prefix stay
	upd := valid
	upd.Prefix = "c"
	_, err = UpdatePolicy(ctx, "p1", upd)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	upd = valid
	upd.Schedule, upd.KeepRuns, upd.Repos, upd.Orgs = "@weekly", 7, nil, []string{}
	p, err = UpdatePolicy(ctx, "p1", upd)
	require.NoError(t, err)
	assert.Empty(t, p.OrgIDs)
	assert.Equal(t, []int64{1}, p.RepoIDs, "kept: not sent")
	assert.Equal(t, 7, p.KeepRuns)
	entry := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "admin.backup_policy.updated", TargetID: p.ID})
	assert.Contains(t, entry.Data, `"keep_runs":7`)
	_, err = UpdatePolicy(ctx, "missing", upd)
	require.ErrorIs(t, err, util.ErrNotExist)

	require.NoError(t, DeletePolicy(ctx, "p1"))
	unittest.AssertNotExistsBean(t, &backup_model.Policy{ID: p.ID})
	unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "admin.backup_policy.deleted", TargetID: p.ID})
}

// Azure Blob with the Archive tier: bundles are archived, the catalog stays in the default tier (Hot).
func TestRunAzureBlobTier(t *testing.T) {
	ctx, _ := setup(t)
	cfg := storagetest.Azurite(t, "backup-policies", "base/")
	t.Cleanup(test.MockVariableValue(&setting.BackupProfiles, map[string]*setting.Storage{"azure": cfg}))
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "archive", Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "azure", Prefix: fmt.Sprint(time.Now().UnixNano()), Tier: "Archive", Enabled: true})
	require.NoError(t, err)
	run := runAt(ctx, t, p, 0)
	require.Equal(t, backup_model.RunSucceeded, run.Status)
	assert.Equal(t, 1, run.ObjectsSent)

	store, err := storage.NewTieredStorage(cfg)
	require.NoError(t, err)
	b := latestBundle(t, 1)
	tier, err := store.ObjectTier(key(p, fmt.Sprintf("repos/1/chain-%d/full-%d.bundle", b, b)))
	require.NoError(t, err)
	assert.Equal(t, "Archive", tier)
	tier, err = store.ObjectTier(key(p, run.Catalog))
	require.NoError(t, err)
	assert.Equal(t, "Hot", tier)
	obj, err := store.Open(key(p, run.Catalog))
	require.NoError(t, err)
	defer obj.Close()
	var c Catalog
	require.NoError(t, json.NewDecoder(obj).Decode(&c))
	assert.Equal(t, "Archive", c.Repos[0].Objects[0].Tier)

	// unchanged: nothing but the catalog
	run = runAt(ctx, t, p, 1)
	assert.Zero(t, run.ObjectsSent)
}
