// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package azurestorage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	"forgejo.org/services/projectsnapshot"
	"forgejo.org/services/repobundle"
	repo_service "forgejo.org/services/repository"
	"forgejo.org/services/secretpurge"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/storage/armstorage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gitIn runs git in dir with a fixed identity.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// commit adds a commit with one file to branch of the bare repository at dir, without hooks.
func commit(t *testing.T, dir, branch, content string) string {
	t.Helper()
	cmd := exec.Command("git", "hash-object", "-w", "--stdin")
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(content)
	out, err := cmd.Output()
	require.NoError(t, err)
	tree := gitInStdin(t, dir, "100644 blob "+strings.TrimSpace(string(out))+"\tfile.txt\n", "mktree")
	args := []string{"commit-tree", tree, "-m", content}
	if parent, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "-q", "refs/heads/"+branch).Output(); err == nil {
		args = append(args, "-p", strings.TrimSpace(string(parent)))
	}
	c := gitIn(t, dir, args...)
	gitIn(t, dir, "update-ref", "refs/heads/"+branch, c)
	return c
}

func gitInStdin(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

func refsOf(t *testing.T, dir string) string {
	t.Helper()
	return gitIn(t, dir, "for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/", "refs/tags/")
}

// copySnapshot makes a snapshot's files appear under SNAPSHOT_DIR of the share, as Azure Files shows them on an NFS
// mount: a copy of everything in the share at that moment, earlier snapshots aside.
func copySnapshot(t *testing.T, share, at string) {
	src := repostorage.SharePath(share)
	dst := provider{}.SnapshotPath(share, at)
	require.NoError(t, os.MkdirAll(dst, 0o755))
	entries, err := os.ReadDir(src)
	require.NoError(t, err)
	for _, e := range entries {
		if e.Name() == setting.RepoStorage.Azure.SnapshotDir {
			continue
		}
		out, err := exec.Command("cp", "-a", filepath.Join(src, e.Name()), dst).CombinedOutput()
		require.NoError(t, err, "%s", out)
	}
}

// snapshotEnv is an organization project on an Azure share of the fake ARM, with by-id repositories.
func snapshotEnv(t *testing.T) (*fakeARM, *repo_model.RepoGroup, *user_model.User, *user_model.User) {
	f := setup(t)
	t.Cleanup(test.MockVariableValue(&setting.RepoStorage.Provider, "azure"))
	t.Cleanup(test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID))
	t.Cleanup(test.MockVariableValue(&setting.RepoStorage.SharesRoot, t.TempDir()))
	t.Cleanup(test.MockVariableValue(&setting.RepoStorage.Azure.SnapshotDir, ".snapshot"))
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	group, err := repo_model.CreateRepoGroup(db.DefaultContext, org, "snapped", "")
	require.NoError(t, err)
	require.NoError(t, Provision(t.Context(), group.StorageShare(), time.Minute))
	f.onSnapshot = func(_, share, at string) { copySnapshot(t, share, at) }
	return f, group, org, admin
}

func newRepo(t *testing.T, admin, org *user_model.User, group *repo_model.RepoGroup, name string) *repo_model.Repository {
	t.Helper()
	repo, err := repo_service.CreateRepositoryDirectly(db.DefaultContext, admin, org, repo_service.CreateRepoOptions{
		Name: name, GroupID: group.ID, IsPrivate: true, DefaultBranch: "main",
	})
	require.NoError(t, err)
	require.Equal(t, group.StorageShare(), repo.StorageShare)
	commit(t, repo.RepoPath(), "main", name+" one")
	return repo
}

func TestProjectSnapshotRestore(t *testing.T) {
	f, group, org, admin := snapshotEnv(t)
	ctx := t.Context()
	api := newRepo(t, admin, org, group, "api")
	web := newRepo(t, admin, org, group, "web")
	commit(t, web.RepoPath(), "feature", "web feature")
	gitIn(t, web.RepoPath(), "tag", "v1", "main")

	s, err := projectsnapshot.Take(ctx, group, "manual")
	require.NoError(t, err)
	assert.Len(t, s.Repos, 2)
	assert.Equal(t, []string{s.SnapshotID}, f.snapshots[orgAcct+"/"+group.StorageShare()])
	assert.Equal(t, 1, unittest.GetCount(t, &audit_model.Entry{Action: "org.project.snapshot_created", GroupID: group.ID}))
	apiAt, webAt := refsOf(t, api.RepoPath()), refsOf(t, web.RepoPath())

	// after the snapshot: api moves on and gets a branch, web is deleted, cli is added
	commit(t, api.RepoPath(), "main", "api two")
	commit(t, api.RepoPath(), "later", "api later")
	require.NoError(t, repo_service.DeleteRepositoryDirectly(db.DefaultContext, web.ID, repo_service.DeleteRepositoryOpts{}))
	cli := newRepo(t, admin, org, group, "cli")
	cliAt := refsOf(t, cli.RepoPath())

	t.Run("in place", func(t *testing.T) {
		report, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.NoError(t, err)
		require.Len(t, report.Repos, 3)
		assert.Equal(t, "restored", report.Repos[0].Result)
		assert.Equal(t, "recreated", report.Repos[1].Result)
		assert.Equal(t, projectsnapshot.Outcome{Name: "cli", NewRepoID: cli.ID, Result: "skipped", Reason: "added"}, *report.Repos[2])

		assert.Equal(t, apiAt, refsOf(t, api.RepoPath()), "branches and tags as in the snapshot, the later branch gone")
		web2, err := repo_model.GetRepositoryByID(db.DefaultContext, report.Repos[1].NewRepoID)
		require.NoError(t, err)
		assert.Equal(t, "web", web2.Name)
		assert.Equal(t, group.ID, web2.GroupID)
		assert.Equal(t, webAt, refsOf(t, web2.RepoPath()))
		assert.Equal(t, cliAt, refsOf(t, cli.RepoPath()), "a repository added since is left as it is")
		branch := unittest.AssertExistsAndLoadBean(t, &git_model.Branch{RepoID: web2.ID, Name: "feature"})
		assert.False(t, branch.IsDeleted)

		assert.Equal(t, 1, unittest.GetCount(t, &audit_model.Entry{Action: "org.project.restored_from_snapshot", GroupID: group.ID}))
		assert.Equal(t, 2, unittest.GetCount(t, &audit_model.Entry{Action: "repo.repository.restored_from_snapshot"}))
	})

	t.Run("into a new project", func(t *testing.T) {
		// the new project's share is prepared in the background first: nothing is restored until it is ready
		_, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID, NewProject: "snapped-copy"})
		require.True(t, repostorage.IsErrShareNotReady(err), "%v", err)
		report := restoreNew(t, s.ID, "snapped-copy")
		share := fmt.Sprintf("p-%d", report.GroupID)
		assert.Equal(t, share, fmt.Sprintf("p-%d", report.GroupID))
		assert.NotEqual(t, group.ID, report.GroupID)
		require.Len(t, report.Repos, 2)
		for i, want := range []string{apiAt, webAt} {
			assert.Equal(t, "recreated", report.Repos[i].Result)
			repo, err := repo_model.GetRepositoryByID(db.DefaultContext, report.Repos[i].NewRepoID)
			require.NoError(t, err)
			assert.Equal(t, report.GroupID, repo.GroupID)
			assert.Equal(t, want, refsOf(t, repo.RepoPath()))
		}
		// a project that holds repositories is never a target
		_, err = projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID, NewProject: "snapped-copy"})
		require.ErrorContains(t, err, "not empty")
	})

	t.Run("read-only during the restore", func(t *testing.T) {
		defer test.MockVariableValue(&setting.RepoStorage.MoveLockTimeout, 100*time.Millisecond)()
		var refused []error
		defer test.MockVariableValue(&repobundle.AfterEmptyCheck, func(_ context.Context, repo *repo_model.Repository) {
			// another request, while the restore fills the repository
			_, release, err := repo_module.LockWrite(context.Background(), repo)
			if err == nil {
				release()
			}
			refused = append(refused, err)
		})()
		report, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.NoError(t, err)
		// web was created again by the first restore, under a new ID: its name is taken now
		assert.Equal(t, "name_taken", report.Repos[1].Reason)
		require.Len(t, refused, 1)
		for _, err := range refused {
			assert.True(t, repo_model.IsErrSwitchingStorage(err), "%v", err)
		}
		_, release, err := repo_module.LockWrite(ctx, api)
		require.NoError(t, err, "writable again after the restore")
		release()

		// and a change running in a repository keeps the restore out
		_, release, err = repo_module.LockWriteExclusive(ctx, api.ID)
		require.NoError(t, err)
		_, err = projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		release()
		require.ErrorIs(t, err, repo_module.ErrWriteBusy)
	})

	t.Run("a damaged snapshot changes nothing", func(t *testing.T) {
		commit(t, api.RepoPath(), "main", "api three")
		before := refsOf(t, api.RepoPath())
		objects := filepath.Join(provider{}.SnapshotPath(s.Share, s.SnapshotID), s.Repos[0].Folder, "objects")
		require.NoError(t, os.Rename(objects, objects+".gone"))
		_, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.ErrorContains(t, err, "is damaged")
		require.NoError(t, os.Rename(objects+".gone", objects))
		assert.Equal(t, before, refsOf(t, api.RepoPath()))
	})

	t.Run("a secret purge flags the snapshot", func(t *testing.T) {
		missing := strings.Repeat("0", 39) + "1"
		report, err := secretpurge.Purge(ctx, api, secretpurge.Options{Objects: []string{missing}, DryRun: true})
		require.NoError(t, err)
		step := purgeStep(t, report, "snapshots")
		require.Len(t, step.Items, 2, "the snapshot, and the repository restored from it")
		assert.False(t, step.Done)
		assert.Contains(t, step.Items[0], s.SnapshotID)
		assert.Contains(t, step.Items[1], "was restored from a snapshot that holds this repository")

		report, err = secretpurge.Purge(ctx, api, secretpurge.Options{Objects: []string{missing}})
		require.NoError(t, err)
		assert.True(t, purgeStep(t, report, "snapshots").Done)
		assert.False(t, report.Complete, "the snapshot still holds the bytes")
		flagged, err := repo_model.GetProjectSnapshot(db.DefaultContext, s.ID)
		require.NoError(t, err)
		assert.Equal(t, []int64{api.ID}, flagged.PurgedRepoIDs)

		commit(t, api.RepoPath(), "main", "api after the purge")
		after := refsOf(t, api.RepoPath())
		restored, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.NoError(t, err)
		assert.Equal(t, projectsnapshot.Outcome{RepoID: api.ID, Name: "api", Result: "skipped", Reason: "purged"}, *restored.Repos[0])
		assert.Equal(t, after, refsOf(t, api.RepoPath()), "never brought back from a flagged snapshot")
	})
}

// restoreNew restores a snapshot into a new project, once its share is ready.
func restoreNew(t *testing.T, snapshotID int64, name string) *projectsnapshot.Report {
	t.Helper()
	return restoreNewWith(t, projectsnapshot.RestoreOptions{SnapshotID: snapshotID, NewProject: name})
}

// restoreNewWith is restoreNew with every option.
func restoreNewWith(t *testing.T, opts projectsnapshot.RestoreOptions) *projectsnapshot.Report {
	t.Helper()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	report, err := projectsnapshot.Restore(t.Context(), admin, opts)
	if repostorage.IsErrShareNotReady(err) {
		waitShare(t, report.GroupID)
		report, err = projectsnapshot.Restore(t.Context(), admin, opts)
	}
	require.NoError(t, err)
	return report
}

// newProjectFor creates the project a restore of the snapshot goes to, with its share ready, and restores nothing.
func newProjectFor(t *testing.T, snapshotID int64, name string) {
	t.Helper()
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	report, err := projectsnapshot.Restore(t.Context(), admin, projectsnapshot.RestoreOptions{SnapshotID: snapshotID, NewProject: name})
	require.True(t, repostorage.IsErrShareNotReady(err), "%v", err)
	waitShare(t, report.GroupID)
}

// held reports whether someone else holds the global lock key.
func held(key string) bool {
	ok, _, release, err := globallock.TryLock(context.Background(), key)
	if ok {
		release()
	}
	return err == nil && !ok
}

func waitShare(t *testing.T, groupID int64) {
	t.Helper()
	require.Eventually(t, func() bool {
		row, err := repo_model.GetAzureStorageShare(db.DefaultContext, fmt.Sprintf("p-%d", groupID))
		return err == nil && row != nil && row.Ready
	}, 10*time.Second, 10*time.Millisecond)
}

// outcomes maps each repository of a report to its result and reason.
func outcomes(r *projectsnapshot.Report) map[string]string {
	out := map[string]string{}
	for _, o := range r.Repos {
		out[o.Name] = strings.TrimSuffix(o.Result+" "+o.Reason, " ")
	}
	return out
}

func purgeStep(t *testing.T, r *secretpurge.Report, name string) *secretpurge.Step {
	t.Helper()
	for _, s := range r.Steps {
		if s.Name == name {
			return s
		}
	}
	require.FailNow(t, "no step "+name)
	return nil
}

func TestProjectSnapshotScheduleAndRetention(t *testing.T) {
	f, group, org, admin := snapshotEnv(t)
	ctx := t.Context()
	defer test.MockVariableValue(&setting.Backups.ProjectSnapshots, true)()
	defer test.MockVariableValue(&setting.Backups.ProjectSnapshotInterval, 24*time.Hour)()
	defer test.MockVariableValue(&setting.Backups.ProjectSnapshotRetentionDays, 14)()
	key := orgAcct + "/" + group.StorageShare()

	empty, err := repo_model.CreateRepoGroup(db.DefaultContext, org, "empty", "")
	require.NoError(t, err)
	newRepo(t, admin, org, group, "api")

	day := int64(24 * 3600)
	start := timeutil.TimeStampNow()
	for i := range 20 {
		timeutil.MockSet(start.Add(int64(i) * day).AsTime())
		require.NoError(t, projectsnapshot.Run(ctx))
		// a second run the same day takes none
		timeutil.MockSet(start.Add(int64(i)*day + 3600).AsTime())
		require.NoError(t, projectsnapshot.Run(ctx))
	}
	timeutil.MockUnset()
	rows, err := repo_model.FindProjectSnapshots(db.DefaultContext, group.ID)
	require.NoError(t, err)
	assert.Len(t, rows, 14, "one a day, the last 14 days")
	assert.Len(t, f.snapshots[key], 14, "the expired ones are deleted in Azure too")
	assert.Equal(t, 6, unittest.GetCount(t, &audit_model.Entry{Action: "org.project.snapshot_deleted", GroupID: group.ID}))
	none, err := repo_model.FindProjectSnapshots(db.DefaultContext, empty.ID)
	require.NoError(t, err)
	assert.Empty(t, none, "a project without repositories has nothing to snapshot")

	// the newest snapshot of a live project is kept past its retention; a deleted project's goes
	require.NoError(t, projectsnapshot.Expire(ctx, timeutil.TimeStampNow().Add(100*day)))
	rows, err = repo_model.FindProjectSnapshots(db.DefaultContext, group.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, []string{rows[0].SnapshotID}, f.snapshots[key])
	_, err = db.GetEngine(db.DefaultContext).Exec("UPDATE repository SET group_id = 0 WHERE group_id = ?", group.ID)
	require.NoError(t, err)
	_, err = db.DeleteByID[repo_model.RepoGroup](db.DefaultContext, group.ID)
	require.NoError(t, err)
	require.NoError(t, projectsnapshot.Expire(ctx, timeutil.TimeStampNow().Add(100*day)))
	assert.Empty(t, f.snapshots[key])
	assert.Zero(t, unittest.GetCount(t, &repo_model.ProjectSnapshot{}))
}

func TestProjectSnapshotList(t *testing.T) {
	f, group, org, admin := snapshotEnv(t)
	api := newRepo(t, admin, org, group, "api")
	s, err := projectsnapshot.Take(t.Context(), group, "manual")
	require.NoError(t, err)
	// one the operator took in Azure, after it
	later := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	f.mu.Lock()
	f.snapshots[orgAcct+"/"+group.StorageShare()] = append(f.snapshots[orgAcct+"/"+group.StorageShare()], later.Format("2006-01-02T15:04:05.0000000Z"))
	f.mu.Unlock()
	held, err := projectsnapshot.HoldingRepo(t.Context(), api)
	require.NoError(t, err)
	require.Len(t, held, 2)
	assert.Equal(t, s.ID, held[0].Row.ID)
	assert.Nil(t, held[1].Row)
	assert.Equal(t, later, held[1].Created)
}

func TestProjectSnapshotFallback(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.RepoStorage.Provider, "local")()
	assert.Nil(t, repostorage.GetSnapshotter(), "the local provider (a volume, EFS) takes no snapshots")
	group := &repo_model.RepoGroup{OwnerID: 3, Name: "local", LowerName: "local"}
	require.NoError(t, db.Insert(db.DefaultContext, group))
	_, err := projectsnapshot.Take(t.Context(), group, "manual")
	require.ErrorIs(t, err, projectsnapshot.ErrNoSnapshots)
	require.ErrorContains(t, err, "bundles")
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	_, err = projectsnapshot.Restore(t.Context(), admin, projectsnapshot.RestoreOptions{SnapshotID: 1})
	require.ErrorIs(t, err, projectsnapshot.ErrNoSnapshots)
	defer test.MockVariableValue(&setting.Backups.ProjectSnapshots, true)()
	require.NoError(t, projectsnapshot.Run(t.Context()), "the schedule does nothing without snapshots")
}

func TestSnapshotDelete(t *testing.T) {
	f := setup(t)
	require.NoError(t, Provision(t.Context(), orgShare, time.Minute))
	c, err := getClient()
	require.NoError(t, err)
	_, err = c.shares.Delete(t.Context(), fakeGroup, orgAcct, orgShare, &armstorage.FileSharesClientDeleteOptions{XMSSnapshot: new("")})
	require.ErrorIs(t, err, errDeleteRefused, "an empty snapshot would delete the share")
	for _, v := range []string{" ", "\t", "2026-12-24", "x2026-12-24T10:00:00.0000000Z"} {
		_, err = c.shares.Delete(t.Context(), fakeGroup, orgAcct, orgShare, &armstorage.FileSharesClientDeleteOptions{XMSSnapshot: &v})
		require.ErrorIs(t, err, errDeleteRefused, "%q is no snapshot time: Go would send it empty or Azure would refuse it", v)
	}
	at := "2026-12-24T10:00:00.0000000Z"
	_, err = c.shares.Delete(t.Context(), fakeGroup, orgAcct, orgShare, &armstorage.FileSharesClientDeleteOptions{XMSSnapshot: &at, Include: new("snapshots")})
	require.ErrorIs(t, err, errDeleteRefused, "a query but api-version")
	shareURL := "https://management.azure.com/subscriptions/s/resourceGroups/g/providers/Microsoft.Storage/storageAccounts/a/fileServices/default/shares/x"
	for name, r := range map[string]func(*http.Request){
		"two headers": func(r *http.Request) { r.Header["x-ms-snapshot"] = []string{at}; r.Header.Set("x-ms-snapshot", at) },
		"another parameter": func(r *http.Request) {
			r.Header.Set("x-ms-snapshot", at)
			r.URL.RawQuery = "api-version=2024-01-01&$include=snapshots"
		},
		"no api-version": func(r *http.Request) { r.Header.Set("x-ms-snapshot", at); r.URL.RawQuery = "" },
		"another path":   func(r *http.Request) { r.Header.Set("x-ms-snapshot", at); r.URL.Path += "/x" },
	} {
		req, err := http.NewRequest(http.MethodDelete, shareURL+"?api-version=2024-01-01", nil)
		require.NoError(t, err)
		r(req)
		assert.False(t, isSnapshotDelete(req), name)
	}
	ok, err := http.NewRequest(http.MethodDelete, shareURL+"?api-version=2024-01-01", nil)
	require.NoError(t, err)
	ok.Header["x-ms-snapshot"] = []string{at}
	assert.True(t, isSnapshotDelete(ok))
	require.Error(t, provider{}.DeleteSnapshot(t.Context(), orgShare, "not a time"))
	snap, err := provider{}.CreateSnapshot(t.Context(), orgShare)
	require.NoError(t, err)
	require.NoError(t, provider{}.DeleteSnapshot(t.Context(), orgShare, snap.ID))
	require.NoError(t, provider{}.DeleteSnapshot(t.Context(), orgShare, snap.ID), "one that is gone is no error")
	assert.Empty(t, f.snapshots[orgAcct+"/"+orgShare])
	assert.Equal(t, 2, f.count("DELETE", pathShare.String()))
}

func TestProjectSnapshotRestoreSkips(t *testing.T) {
	_, group, org, admin := snapshotEnv(t)
	ctx := t.Context()
	repos := map[string]*repo_model.Repository{}
	for _, name := range []string{"plain", "mirror", "archived", "trashed", "elsewhere", "at-root", "other-org"} {
		repos[name] = newRepo(t, admin, org, group, name)
	}
	s, err := projectsnapshot.Take(ctx, group, "manual")
	require.NoError(t, err)

	other, err := repo_model.CreateRepoGroup(db.DefaultContext, org, "other", "")
	require.NoError(t, err)
	for name, set := range map[string]string{
		"mirror": "is_mirror = true", "archived": "is_archived = true", "trashed": "trashed_unix = 1",
		"elsewhere": fmt.Sprintf("group_id = %d, group_name = 'other'", other.ID), "other-org": "owner_id = 2",
		"at-root": "group_id = 0, group_name = ''",
	} {
		_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE repository SET "+set+" WHERE id = ?", repos[name].ID)
		require.NoError(t, err)
	}

	report, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"plain": "restored", "mirror": "skipped mirror", "archived": "skipped archived", "trashed": "skipped trashed",
		"elsewhere": "skipped moved to other", "at-root": "skipped moved to the organization root", "other-org": "skipped moved",
	}, outcomes(report))

	t.Run("into a new project the live repositories are checked too", func(t *testing.T) {
		report := restoreNew(t, s.ID, "skips-copy")
		assert.Equal(t, map[string]string{
			"plain": "recreated", "mirror": "skipped mirror", "archived": "recreated", "trashed": "skipped trashed",
			"elsewhere": "skipped moved to other", "at-root": "skipped moved to the organization root", "other-org": "skipped moved",
		}, outcomes(report))
		for _, o := range report.Repos {
			if o.Result == "recreated" {
				repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: o.NewRepoID})
				assert.Equal(t, report.GroupID, repo.GroupID)
				assert.Equal(t, o.Name == "archived", repo.IsArchived, "%s keeps its archived state", o.Name)
			}
		}
	})

	t.Run("an existing project is only taken if a restore created it", func(t *testing.T) {
		_, err := repo_model.CreateRepoGroup(db.DefaultContext, org, "not-a-copy", "")
		require.NoError(t, err)
		_, err = projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID, NewProject: "not-a-copy"})
		require.ErrorContains(t, err, "name a new project")
	})

	t.Run("a copy outside the snapshot is refused", func(t *testing.T) {
		dir := filepath.Join(provider{}.SnapshotPath(s.Share, s.SnapshotID), s.Repos[0].Folder)
		require.NoError(t, os.Rename(dir, dir+".real"))
		defer func() { require.NoError(t, os.Remove(dir)); require.NoError(t, os.Rename(dir+".real", dir)) }()
		require.NoError(t, os.Symlink(repos["plain"].RepoPath(), dir))
		_, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.ErrorContains(t, err, "outside the snapshot")
	})

	t.Run("nothing changes in maintenance mode", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Maintenance.Mode, setting.MaintenanceReadOnly)()
		_, err := projectsnapshot.Take(ctx, group, "manual")
		require.ErrorIs(t, err, projectsnapshot.ErrReadOnly)
		require.ErrorIs(t, projectsnapshot.Delete(ctx, s, "manual"), projectsnapshot.ErrReadOnly)
		_, err = projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.ErrorIs(t, err, projectsnapshot.ErrReadOnly)
		defer test.MockVariableValue(&setting.Backups.ProjectSnapshots, true)()
		before := unittest.GetCount(t, &repo_model.ProjectSnapshot{})
		require.NoError(t, projectsnapshot.Run(ctx))
		assert.Equal(t, before, unittest.GetCount(t, &repo_model.ProjectSnapshot{}), "the schedule takes none")
	})
}

func TestProjectSnapshotRaces(t *testing.T) {
	f, group, org, admin := snapshotEnv(t)
	ctx := t.Context()
	api := newRepo(t, admin, org, group, "api")
	s, err := projectsnapshot.Take(ctx, group, "manual")
	require.NoError(t, err)
	missing := strings.Repeat("0", 39) + "1"

	t.Run("a restore waiting for a purge decides on the purge's flags", func(t *testing.T) {
		defer test.MockVariableValue(&setting.RepoStorage.MoveLockTimeout, time.Minute)()
		// the purge holds the repository while the restore starts
		_, unlock, err := repo_module.LockWriteExclusive(ctx, api.ID)
		require.NoError(t, err)
		release := sync.OnceFunc(unlock) // released even if a require below stops the subtest
		defer release()
		baseline := unittest.GetCount(t, &audit_model.Entry{Action: "org.project.restored_from_snapshot"})
		done := make(chan *projectsnapshot.Report, 1)
		go func() {
			report, err := projectsnapshot.Restore(context.Background(), admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
			assert.NoError(t, err)
			done <- report
		}()
		// the restore checked the stale row and waits for the lock now
		require.Eventually(t, func() bool {
			n, _ := db.GetEngine(db.DefaultContext).Count(&audit_model.Entry{Action: "org.project.restored_from_snapshot"})
			return int(n) > baseline
		}, 10*time.Second, 10*time.Millisecond)
		require.NoError(t, repo_model.MarkProjectSnapshotPurged(db.DefaultContext, s.ID, api.ID))
		release()
		report := <-done
		require.NotNil(t, report)
		assert.Equal(t, map[string]string{"api": "skipped purged"}, outcomes(report))
		_, err = db.GetEngine(db.DefaultContext).Exec("UPDATE project_snapshot SET purged_repo_ids = '[]' WHERE id = ?", s.ID)
		require.NoError(t, err)
	})

	t.Run("a snapshot waits for a purge listing the share's snapshots", func(t *testing.T) {
		key := orgAcct + "/" + group.StorageShare()
		_, unlock, err := projectsnapshot.LockShare(ctx, group.StorageShare())
		require.NoError(t, err)
		release := sync.OnceFunc(unlock) // released even if a require below stops the subtest
		defer release()
		taken := make(chan error, 1)
		go func() {
			// held() below probes the project's lock by taking it for a moment, and Take only tries that lock: a Take
			// that lost to the probe starts again
			for {
				if _, err := projectsnapshot.Take(context.Background(), group, "manual"); !errors.Is(err, util.ErrAlreadyExist) {
					taken <- err
					return
				}
			}
		}()
		// Take holds the project's lock once it runs, and waits for the share's after it
		require.Eventually(t, func() bool { return held(fmt.Sprintf("project_snapshot_%d", group.ID)) }, 10*time.Second, time.Millisecond)
		f.mu.Lock()
		n := len(f.snapshots[key])
		f.mu.Unlock()
		assert.Equal(t, 1, n, "none taken while the purge holds the share")
		release()
		require.NoError(t, <-taken)
		assert.Len(t, f.snapshots[key], 2)
	})

	t.Run("a snapshot started before a purge ended is never restored from", func(t *testing.T) {
		latest, err := repo_model.LatestProjectSnapshot(db.DefaultContext, group.ID)
		require.NoError(t, err)
		require.Empty(t, latest.PurgedRepoIDs)
		require.NoError(t, repo_model.RecordProjectSnapshotPurge(db.DefaultContext, api.ID, latest.CreatedUnix))
		report, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: latest.ID})
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"api": "skipped purged"}, outcomes(report), "unflagged, but purged since it started")
	})

	t.Run("a purge of a recreated repository flags the snapshots of its source", func(t *testing.T) {
		web := newRepo(t, admin, org, group, "web")
		timeutil.MockSet(time.Now().Add(time.Hour)) // after the purge recorded above
		defer timeutil.MockUnset()
		s2, err := projectsnapshot.Take(ctx, group, "manual")
		require.NoError(t, err)
		require.NoError(t, repo_service.DeleteRepositoryDirectly(db.DefaultContext, web.ID, repo_service.DeleteRepositoryOpts{}))
		report, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s2.ID})
		require.NoError(t, err)
		require.Equal(t, "recreated", outcomes(report)["web"])
		web2, err := repo_model.GetRepositoryByID(db.DefaultContext, report.Repos[1].NewRepoID)
		require.NoError(t, err)

		_, err = secretpurge.Purge(ctx, web2, secretpurge.Options{Objects: []string{missing}})
		require.NoError(t, err)
		flagged, err := repo_model.GetProjectSnapshot(db.DefaultContext, s2.ID)
		require.NoError(t, err)
		assert.Contains(t, flagged.PurgedRepoIDs, web.ID, "the copy of the source holds the purged objects too")
		copied := restoreNew(t, s2.ID, "lineage-copy")
		assert.Equal(t, "skipped purged", outcomes(copied)["web"])
	})

	t.Run("no snapshot past the cap", func(t *testing.T) {
		key := orgAcct + "/" + group.StorageShare()
		f.mu.Lock()
		for i := len(f.snapshots[key]); i < setting.MaxProjectSnapshots; i++ {
			f.snapshots[key] = append(f.snapshots[key], time.Date(2027, 1, 1, 0, 0, i, 0, time.UTC).Format(snapshotTimeLayout))
		}
		f.mu.Unlock()
		_, err := projectsnapshot.Take(ctx, group, "manual")
		require.ErrorContains(t, err, "takes none past")
	})
}

func TestProjectSnapshotNewProjectDuringPurge(t *testing.T) {
	_, group, org, admin := snapshotEnv(t)
	defer test.MockVariableValue(&setting.RepoStorage.MoveLockTimeout, time.Minute)()
	api := newRepo(t, admin, org, group, "api")
	s, err := projectsnapshot.Take(t.Context(), group, "manual")
	require.NoError(t, err)
	newProjectFor(t, s.ID, "during-purge")

	// a real purge of api holds its write lock and waits before it removes anything
	pruning, prune := make(chan struct{}), make(chan struct{})
	defer test.MockVariableValue(&secretpurge.BeforePrune, func(context.Context, *repo_model.Repository) {
		close(pruning)
		<-prune
	})()
	purged := make(chan error)
	go func() {
		_, err := secretpurge.Purge(context.Background(), api, secretpurge.Options{Objects: []string{strings.Repeat("0", 39) + "1"}})
		purged <- err
	}()
	<-pruning

	recorded := func() int64 {
		n, err := db.GetEngine(db.DefaultContext).Count(&audit_model.Entry{Action: "org.project.restored_from_snapshot"})
		require.NoError(t, err)
		return n
	}
	before := recorded()
	restored := make(chan *projectsnapshot.Report)
	go func() {
		report, err := projectsnapshot.Restore(context.Background(), admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID, NewProject: "during-purge"})
		assert.NoError(t, err)
		restored <- report
	}()
	require.Eventually(t, func() bool {
		n, _ := db.GetEngine(db.DefaultContext).Count(&audit_model.Entry{Action: "org.project.restored_from_snapshot"})
		return n > before // checked and recorded, so it waits for api's write lock next
	}, 10*time.Second, time.Millisecond)
	close(prune)
	require.NoError(t, <-purged)
	report := <-restored
	require.NotNil(t, report)
	assert.Equal(t, map[string]string{"api": "skipped purged"}, outcomes(report), "never a copy of the objects the purge removed")
	assert.Zero(t, unittest.GetCount(t, &repo_model.Repository{GroupID: report.GroupID}))
}

func TestProjectSnapshotRestoreFailures(t *testing.T) {
	_, group, org, admin := snapshotEnv(t)
	ctx := t.Context()
	api := newRepo(t, admin, org, group, "api")
	web := newRepo(t, admin, org, group, "web")
	s, err := projectsnapshot.Take(ctx, group, "manual")
	require.NoError(t, err)
	copyOf := func(name string) string {
		for _, e := range s.Repos {
			if e.Name == name {
				return filepath.Join(provider{}.SnapshotPath(s.Share, s.SnapshotID), e.Folder)
			}
		}
		require.FailNow(t, name)
		return ""
	}
	// damages a copy once it passed the checks, while the first repository is filled
	damage := func(name string) func() {
		objects := filepath.Join(copyOf(name), "objects")
		done := false
		restore := test.MockVariableValue(&repobundle.AfterEmptyCheck, func(context.Context, *repo_model.Repository) {
			if !done {
				done = true
				require.NoError(t, os.Rename(objects, objects+".gone"))
			}
		})
		return func() {
			restore()
			require.NoError(t, os.Rename(objects+".gone", objects))
		}
	}

	t.Run("a repository that fails is reported with what came before", func(t *testing.T) {
		require.NoError(t, repo_service.DeleteRepositoryDirectly(db.DefaultContext, web.ID, repo_service.DeleteRepositoryOpts{}))
		defer damage("web")()
		_, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.ErrorContains(t, err, "api ("+fmt.Sprint(api.ID)+"): restored")
		require.ErrorContains(t, err, "web ("+fmt.Sprint(web.ID)+"): not restored")
		assert.Zero(t, unittest.GetCount(t, &repo_model.Repository{GroupID: group.ID, LowerName: "web"}), "the new repository is deleted again")
	})

	t.Run("a forced fill that fails is partly restored", func(t *testing.T) {
		defer damage("api")()
		_, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.ErrorContains(t, err, "api ("+fmt.Sprint(api.ID)+"): partly restored")
		require.ErrorContains(t, err, "web ("+fmt.Sprint(web.ID)+"): not restored")
	})

	t.Run("a purge that slips through after the copy deletes it", func(t *testing.T) {
		defer test.MockVariableValue(&repobundle.AfterEmptyCheck, func(_ context.Context, repo *repo_model.Repository) {
			if repo.ID != api.ID {
				require.NoError(t, repo_model.RecordProjectSnapshotPurge(db.DefaultContext, api.ID, s.CreatedUnix))
			}
		})()
		report := restoreNew(t, s.ID, "slipped")
		assert.Equal(t, "skipped purged", outcomes(report)["api"])
		assert.Equal(t, "recreated", outcomes(report)["web"])
		assert.Equal(t, 1, unittest.GetCount(t, &repo_model.Repository{GroupID: report.GroupID}), "only web")
		_, err := db.GetEngine(db.DefaultContext).Exec("DELETE FROM project_snapshot_purge")
		require.NoError(t, err)
	})

	t.Run("a copy that borrows objects is refused", func(t *testing.T) {
		alternates := filepath.Join(copyOf("api"), "objects", "info", "alternates")
		require.NoError(t, os.MkdirAll(filepath.Dir(alternates), 0o755))
		require.NoError(t, os.WriteFile(alternates, []byte(web.RepoPath()+"/objects\n"), 0o644))
		defer func() { require.NoError(t, os.Remove(alternates)) }()
		_, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.ErrorContains(t, err, "alternates")
	})
}

func TestProjectSnapshotLineage(t *testing.T) {
	_, group, org, admin := snapshotEnv(t)
	ctx := t.Context()
	missing := strings.Repeat("0", 39) + "1"
	r1 := newRepo(t, admin, org, group, "lib")
	s1, err := projectsnapshot.Take(ctx, group, "manual")
	require.NoError(t, err)

	// lib is deleted and restored twice, from s1 and then from a snapshot of the restored copy
	hop := func(s *repo_model.ProjectSnapshot, gone *repo_model.Repository) *repo_model.Repository {
		require.NoError(t, repo_service.DeleteRepositoryDirectly(db.DefaultContext, gone.ID, repo_service.DeleteRepositoryOpts{}))
		report, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.NoError(t, err)
		require.Equal(t, "recreated", outcomes(report)["lib"])
		return unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: report.Repos[0].NewRepoID})
	}
	timeutil.MockSet(time.Now().Add(time.Minute))
	r2 := hop(s1, r1)
	s2, err := projectsnapshot.Take(ctx, group, "manual")
	require.NoError(t, err)
	timeutil.MockSet(time.Now().Add(2 * time.Minute))
	r3 := hop(s2, r2)
	timeutil.MockSet(time.Now().Add(3 * time.Minute))
	defer timeutil.MockUnset()
	sources, err := repo_model.ProjectSnapshotSources(db.DefaultContext, r3.ID)
	require.NoError(t, err)
	assert.Equal(t, []int64{r3.ID, r2.ID, r1.ID}, sources)

	report, err := secretpurge.Purge(ctx, r3, secretpurge.Options{Objects: []string{missing}})
	require.NoError(t, err)
	assert.Len(t, purgeStep(t, report, "snapshots").Items, 2, "both snapshots of its sources")
	for _, s := range []*repo_model.ProjectSnapshot{s1, s2} {
		flagged, err := repo_model.GetProjectSnapshot(db.DefaultContext, s.ID)
		require.NoError(t, err)
		assert.Len(t, flagged.PurgedRepoIDs, 1, "snapshot %d", s.ID)
	}

	t.Run("a purge of a descendant keeps an unflagged snapshot from being restored", func(t *testing.T) {
		_, err := db.GetEngine(db.DefaultContext).Exec("UPDATE project_snapshot SET purged_repo_ids = '[]'")
		require.NoError(t, err)
		report := restoreNew(t, s1.ID, "lineage-copy")
		assert.Equal(t, map[string]string{"lib": "skipped purged"}, outcomes(report), "r3, restored from r1 through r2, was purged after s1 started")
	})

	t.Run("a purge of the source names the repositories restored from it", func(t *testing.T) {
		live := newRepo(t, admin, org, group, "app")
		s3, err := projectsnapshot.Take(ctx, group, "manual")
		require.NoError(t, err)
		copied := restoreNew(t, s3.ID, "app-copy")
		var copyID int64
		for _, o := range copied.Repos {
			if o.Name == "app" {
				copyID = o.NewRepoID
			}
		}
		require.NotZero(t, copyID)
		report, err := secretpurge.Purge(ctx, live, secretpurge.Options{Objects: []string{missing}, DryRun: true})
		require.NoError(t, err)
		assert.Contains(t, purgeStep(t, report, "snapshots").Items, fmt.Sprintf("repository %d was restored from a snapshot that holds this repository: purge it too", copyID))
	})
}

func TestProjectSnapshotFailedPurgeIsRecorded(t *testing.T) {
	_, group, org, admin := snapshotEnv(t)
	api := newRepo(t, admin, org, group, "api")
	s, err := projectsnapshot.Take(t.Context(), group, "manual")
	require.NoError(t, err)

	// the run stops once it started to remove objects
	ctx, cancel := context.WithCancel(t.Context())
	defer test.MockVariableValue(&secretpurge.BeforePrune, func(context.Context, *repo_model.Repository) { cancel() })()
	_, err = secretpurge.Purge(ctx, api, secretpurge.Options{Objects: []string{strings.Repeat("0", 39) + "1"}})
	require.Error(t, err)
	has, err := db.GetEngine(db.DefaultContext).Exist(&repo_model.ProjectSnapshotPurge{RepoID: api.ID})
	require.NoError(t, err)
	require.True(t, has, "the purge time is recorded")
	flagged, err := repo_model.GetProjectSnapshot(db.DefaultContext, s.ID)
	require.NoError(t, err)
	require.Empty(t, flagged.PurgedRepoIDs, "it never reached the snapshots")

	report := restoreNew(t, s.ID, "after-failed-purge")
	assert.Equal(t, map[string]string{"api": "skipped purged"}, outcomes(report))
}
