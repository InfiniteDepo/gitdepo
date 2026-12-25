// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	backup_model "forgejo.org/models/backup"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	"forgejo.org/services/repobundle"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// flakyStore is the "s3" profile with failures put in.
type flakyStore struct {
	storage.TieredStorage
	saveErr  func(path string) error
	statSize int64 // set: Stat reports this size
	onSave   func()
	onDelete func()
	saves    []string
	deletes  []string
	delErr   func(path string) error
}

func (f *flakyStore) SaveTier(path string, r io.Reader, size int64, tier string) (int64, error) {
	f.saves = append(f.saves, path)
	if f.onSave != nil {
		f.onSave()
	}
	if f.saveErr != nil {
		if err := f.saveErr(path); err != nil {
			return 0, err
		}
	}
	return f.TieredStorage.SaveTier(path, r, size, tier)
}

func (f *flakyStore) Delete(path string) error {
	f.deletes = append(f.deletes, path)
	if f.onDelete != nil {
		f.onDelete()
	}
	if f.delErr != nil {
		if err := f.delErr(path); err != nil {
			return err
		}
	}
	return f.TieredStorage.Delete(path)
}

type sizedInfo struct {
	os.FileInfo
	size int64
}

func (s sizedInfo) Size() int64 { return s.size }

func (f *flakyStore) Stat(path string) (os.FileInfo, error) {
	info, err := f.TieredStorage.Stat(path)
	if err == nil && f.statSize != 0 {
		info = sizedInfo{info, f.statSize}
	}
	return info, err
}

func flaky(t *testing.T) *flakyStore {
	t.Helper()
	inner, err := storage.NewTieredStorage(setting.BackupProfiles["s3"])
	require.NoError(t, err)
	f := &flakyStore{TieredStorage: inner}
	t.Cleanup(test.MockVariableValue(&OpenProfile, func(string) (storage.TieredStorage, error) { return f, nil }))
	return f
}

func TestRunUploadChecks(t *testing.T) {
	ctx, srv := setup(t)
	f := flaky(t)
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "checks", Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "s3", KeepRuns: 5, Enabled: true})
	require.NoError(t, err)

	f.saveErr = func(path string) error {
		if strings.HasSuffix(path, ".bundle") {
			return errors.New("refused")
		}
		return nil
	}
	run := runAt(ctx, t, p, 0)
	assert.Equal(t, backup_model.RunFailed, run.Status)
	assert.Equal(t, []backup_model.RunError{{RepoID: 1, Reason: "upload"}}, run.Errors)

	// the target stored something else than was sent: the object is deleted and not recorded
	f.saveErr, f.statSize = nil, 1
	run = runAt(ctx, t, p, 1)
	assert.Equal(t, []backup_model.RunError{{RepoID: 1, Reason: "checksum"}}, run.Errors)
	assert.Zero(t, run.ObjectsSent)
	unittest.AssertNotExistsBean(t, &backup_model.Object{PolicyID: p.ID})
	for _, k := range srv.Keys("backups") {
		assert.NotContains(t, k, ".bundle")
	}

	f.statSize = 0
	run = runAt(ctx, t, p, 2)
	assert.Equal(t, backup_model.RunSucceeded, run.Status)
	assert.Equal(t, 1, run.ObjectsSent)
}

// A repository that fails after part of its chain was uploaded keeps those objects, and later runs don't send them
// again.
func TestRunFailedRepoKeepsItsObjects(t *testing.T) {
	ctx, srv := setup(t)
	f := flaky(t)
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	_, err := repobundle.Export(ctx, repo) // the full bundle, before the policy
	require.NoError(t, err)
	commit(t, repo, "a")
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "partial", Repos: []string{"user2/repo1", "org3/repo5"}, Schedule: "@daily", Profile: "s3", KeepRuns: 1, Enabled: true})
	require.NoError(t, err)
	f.saveErr = func(path string) error {
		if strings.Contains(path, "/repos/1/") && strings.Contains(path, "/inc-") {
			return errors.New("refused")
		}
		return nil
	}
	full := latestBundle(t, 1)
	fullKey := key(p, fmt.Sprintf("repos/1/chain-%d/full-%d.bundle", full, full))
	for day := 1; day <= 2; day++ {
		run := runAt(ctx, t, p, day)
		assert.Equal(t, backup_model.RunPartial, run.Status)
		assert.Equal(t, []backup_model.RunError{{RepoID: 1, Reason: "upload"}}, run.Errors)
		assert.NotNil(t, srv.Object("backups", fullKey), "day %d", day)
		assert.Equal(t, 1, unittest.GetCount(t, &backup_model.Object{PolicyID: p.ID, RepoID: 1}))
	}
	n := 0
	for _, s := range f.saves {
		if s == fullKey {
			n++
		}
	}
	assert.Equal(t, 1, n, "sent once")

	f.saveErr = nil
	run := runAt(ctx, t, p, 3)
	assert.Equal(t, backup_model.RunSucceeded, run.Status)
	assert.Equal(t, 2, unittest.GetCount(t, &backup_model.Object{PolicyID: p.ID, RepoID: 1}))
}

func TestRunInterrupted(t *testing.T) {
	ctx, srv := setup(t)
	f := flaky(t)
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "stop", Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "s3", KeepRuns: 5, Enabled: true})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(ctx)
	f.onSave = cancel // shutdown during the run
	run, err := Run(ctx, p.ID, TriggerSchedule)
	require.ErrorIs(t, err, ErrInterrupted)
	assert.Equal(t, backup_model.RunFailed, run.Status)
	stored := unittest.AssertExistsAndLoadBean(t, &backup_model.Run{ID: run.ID})
	assert.Equal(t, backup_model.RunFailed, stored.Status)
	assert.Equal(t, "interrupted", stored.Errors[0].Reason)
	assert.NotZero(t, stored.FinishedUnix)

	// the upload itself went through: it is recorded, so the next run doesn't send it again and retention finds it
	full := latestBundle(t, 1)
	obj := unittest.AssertExistsAndLoadBean(t, &backup_model.Object{PolicyID: p.ID, BundleID: full})
	assert.Equal(t, run.ID, obj.RunID)
	require.NotNil(t, srv.Object("backups", key(p, obj.ObjectKey)))
	f.onSave = nil
	next := runAt(t.Context(), t, p, 1)
	assert.Equal(t, backup_model.RunSucceeded, next.Status)
	assert.Zero(t, next.ObjectsSent)
	assert.Equal(t, 1, unittest.GetCount(t, &backup_model.Object{PolicyID: p.ID}))
}

// Repositories and organizations in the trash stay in the scope, also through an update that doesn't name them.
func TestPolicyTrashedScope(t *testing.T) {
	ctx, _ := setup(t)
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "trash", Repos: []string{"user2/repo1"}, Orgs: []string{"org3"}, Schedule: "@daily", Profile: "s3", KeepRuns: 5, Enabled: true})
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).Exec("UPDATE repository SET trashed_unix = 1 WHERE id = 1")
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).Exec(`UPDATE "user" SET trashed_unix = 1 WHERE id = 3`)
	require.NoError(t, err)

	opts, err := Options(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, []string{"user2/repo1"}, opts.Repos)
	assert.Equal(t, []string{"org3"}, opts.Orgs)
	opts.Repos, opts.Orgs, opts.Schedule = nil, nil, "@weekly"
	p, err = UpdatePolicy(ctx, p.Name, opts)
	require.NoError(t, err)
	assert.Equal(t, []int64{1}, p.RepoIDs)
	assert.Equal(t, []int64{3}, p.OrgIDs)

	run := runAt(ctx, t, p, 0)
	assert.Equal(t, 2, run.ReposOK) // repo1 and org3's repo5

	// the names a GET lists can be sent back, with others
	opts.Repos, opts.Orgs = []string{"User2/Repo1", "user2/repo2"}, []string{"org3", "org17"}
	p, err = UpdatePolicy(ctx, p.Name, opts)
	require.NoError(t, err)
	assert.Equal(t, []int64{1, 2}, p.RepoIDs)
	assert.Equal(t, []int64{3, 17}, p.OrgIDs)

	// but nothing in the trash is added: not to this policy, not to a new one
	_, err = db.GetEngine(ctx).Exec("UPDATE repository SET trashed_unix = 1 WHERE id = 4")
	require.NoError(t, err)
	_, err = db.GetEngine(ctx).Exec(`UPDATE "user" SET trashed_unix = 1 WHERE id = 6`)
	require.NoError(t, err)
	for _, change := range []func(o *PolicyOptions){
		func(o *PolicyOptions) { o.Repos = append(o.Repos, "user5/repo4") },
		func(o *PolicyOptions) { o.Orgs = append(o.Orgs, "org6") },
	} {
		add := opts
		change(&add)
		_, err = UpdatePolicy(ctx, p.Name, add)
		require.ErrorIs(t, err, util.ErrInvalidArgument)
	}
	fresh := opts
	fresh.Name, fresh.Prefix = "trash2", "trash2"
	_, err = CreatePolicy(ctx, fresh)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	// dropped from the scope, an entry in the trash doesn't come back
	opts.Repos = []string{"user2/repo2"}
	p, err = UpdatePolicy(ctx, p.Name, opts)
	require.NoError(t, err)
	assert.Equal(t, []int64{2}, p.RepoIDs)
	opts.Repos = []string{"user2/repo1"}
	_, err = UpdatePolicy(ctx, p.Name, opts)
	require.ErrorIs(t, err, util.ErrInvalidArgument)
}

// A run left marked running is finished on the cron tick, also for a policy that never runs again.
func TestStaleRunOfDisabledPolicy(t *testing.T) {
	ctx, _ := setup(t)
	p, err := CreatePolicy(ctx, PolicyOptions{Name: "off", Repos: []string{"user2/repo1"}, Schedule: "@daily", Profile: "s3"})
	require.NoError(t, err)
	stale := &backup_model.Run{PolicyID: p.ID, Status: backup_model.RunRunning, StartedUnix: timeutil.TimeStampNow()}
	require.NoError(t, backup_model.InsertRun(ctx, stale))
	require.NoError(t, StartDue(ctx))
	stale = unittest.AssertExistsAndLoadBean(t, &backup_model.Run{ID: stale.ID})
	assert.Equal(t, backup_model.RunFailed, stale.Status)
	assert.Equal(t, []backup_model.RunError{{Reason: "interrupted"}}, stale.Errors)
}
