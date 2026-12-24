// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package azurestorage

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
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
		report, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID, NewProject: "snapped-copy"})
		require.True(t, repostorage.IsErrShareNotReady(err), "%v", err)
		share := fmt.Sprintf("p-%d", report.GroupID)
		require.Eventually(t, func() bool {
			row, err := repo_model.GetAzureStorageShare(db.DefaultContext, share)
			return err == nil && row != nil && row.Ready
		}, 10*time.Second, 10*time.Millisecond)
		report, err = projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID, NewProject: "snapped-copy"})
		require.NoError(t, err, "run again with the same name")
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
		require.Len(t, step.Items, 1)
		assert.False(t, step.Done)
		assert.Contains(t, step.Items[0], s.SnapshotID)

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
	// one the operator took in Azure
	f.mu.Lock()
	f.snapshots[orgAcct+"/"+group.StorageShare()] = append(f.snapshots[orgAcct+"/"+group.StorageShare()], "2027-01-01T00:00:00.0000000Z")
	f.mu.Unlock()
	held, err := projectsnapshot.HoldingRepo(t.Context(), api)
	require.NoError(t, err)
	require.Len(t, held, 2)
	assert.Equal(t, s.ID, held[0].Row.ID)
	assert.Nil(t, held[1].Row)
	assert.Equal(t, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), held[1].Created)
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
	require.Error(t, provider{}.DeleteSnapshot(t.Context(), orgShare, "not a time"))
	snap, err := provider{}.CreateSnapshot(t.Context(), orgShare)
	require.NoError(t, err)
	require.NoError(t, provider{}.DeleteSnapshot(t.Context(), orgShare, snap.ID))
	require.NoError(t, provider{}.DeleteSnapshot(t.Context(), orgShare, snap.ID), "one that is gone is no error")
	assert.Empty(t, f.snapshots[orgAcct+"/"+orgShare])
	assert.Equal(t, 2, f.count("DELETE", pathShare.String()))
}
