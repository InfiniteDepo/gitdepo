// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repobundle

import (
	"strings"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRestoreProject(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	s, err := storage.NewStorage(setting.LocalStorageType, &setting.Storage{Path: t.TempDir()})
	require.NoError(t, err)
	defer test.MockVariableValue(&storage.Backups, s)()
	defer timeutil.MockUnset()
	start := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	timeutil.MockSet(start)

	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	pay, err := repo_model.CreateRepoGroup(ctx, org3, "pay", "")
	require.NoError(t, err)
	other, err := repo_model.CreateRepoGroup(ctx, org3, "other", "")
	require.NoError(t, err)

	// commit adds a commit on main of repo (a new branch name moves only that branch) and returns it
	commit := func(repo *repo_model.Repository, branch string) string {
		t.Helper()
		env := []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com"}
		run := func(args ...string) string {
			stdout, stderr, err := git.NewCommand(ctx).AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{Dir: repo.RepoPath(), Env: env})
			require.NoError(t, err, stderr)
			return strings.TrimSpace(stdout)
		}
		tree := run("mktree")
		args := []string{"commit-tree", tree, "-m", util.CryptoRandomString(8)}
		if parent, _, err := git.NewCommand(ctx, "rev-parse", "--verify", "-q", "refs/heads/main").RunStdString(&git.RunOpts{Dir: repo.RepoPath()}); err == nil {
			args = append(args, "-p", strings.TrimSpace(parent))
		}
		sha := run(args...)
		run("update-ref", "refs/heads/"+branch, sha)
		return sha
	}
	create := func(name string, group *repo_model.RepoGroup) *repo_model.Repository {
		t.Helper()
		repo, err := repo_service.CreateRepositoryDirectly(ctx, admin, org3, repo_service.CreateRepoOptions{
			Name: name, GroupID: group.ID, DefaultBranch: "main", ObjectFormatName: git.Sha1ObjectFormat.Name(),
		})
		require.NoError(t, err)
		commit(repo, "main")
		_, err = Export(ctx, repo)
		require.NoError(t, err)
		return repo
	}
	refsOf := func(repo *repo_model.Repository) map[string]string {
		t.Helper()
		refs, err := readRefs(ctx, repo.RepoPath())
		require.NoError(t, err)
		return refs
	}
	byID := func(r *ProjectRestoreReport) map[int64]*ProjectRestoreEntry {
		m := map[int64]*ProjectRestoreEntry{}
		for _, e := range r.Repos {
			m[e.RepoID] = e
		}
		return m
	}

	api := create("api", pay)       // stays in the project, changes since
	web := create("web", pay)       // deleted
	moved := create("moved", pay)   // moved to another project
	legacy := create("legacy", pay) // its first bundle predates the project columns, deleted
	backup := refsOf(api)
	webRefs := refsOf(web)
	_, err = db.GetEngine(ctx).Exec("UPDATE repo_bundle SET owner_id = 0, group_id = 0 WHERE repo_id = ?", legacy.ID)
	require.NoError(t, err)
	timeutil.MockSet(start.Add(25 * time.Hour))
	commit(legacy, "main")
	_, err = Export(ctx, legacy)
	require.NoError(t, err)
	first := start.Add(time.Hour)

	timeutil.MockSet(start.Add(48 * time.Hour))
	commit(api, "feature")
	require.NoError(t, repo_service.DeleteRepositoryDirectly(ctx, web.ID, repo_service.DeleteRepositoryOpts{}))
	require.NoError(t, repo_service.DeleteRepositoryDirectly(ctx, legacy.ID, repo_service.DeleteRepositoryOpts{}))
	moved = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: moved.ID})
	require.NoError(t, repo_service.MoveRepository(ctx, admin, moved, other.ID))
	afterMove := refsOf(api)

	t.Run("dry run", func(t *testing.T) {
		report, err := RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: pay.ID, At: timeutil.TimeStamp(first.Unix()), DryRun: true})
		require.NoError(t, err)
		got := byID(report)
		require.Len(t, got, 4)
		assert.Equal(t, ActionSkip, got[api.ID].Action) // not forced, has refs
		assert.Contains(t, got[api.ID].Reason, "force")
		assert.Equal(t, ActionCreate, got[web.ID].Action)
		assert.Equal(t, "org3/pay/web", got[web.ID].Target)
		assert.Equal(t, pay.ID, got[web.ID].TargetGroupID)
		assert.Equal(t, ActionSkip, got[moved.ID].Action)
		assert.Equal(t, "lives at org3/other/moved now: not moved", got[moved.ID].Reason)
		assert.Equal(t, ActionSkip, got[legacy.ID].Action)
		assert.Contains(t, got[legacy.ID].Reason, "doesn't record its project")

		report, err = RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: pay.ID, At: timeutil.TimeStamp(first.Unix()), Force: true, DryRun: true})
		require.NoError(t, err)
		assert.Equal(t, ActionReplace, byID(report)[api.ID].Action)
		// nothing changed
		assert.Equal(t, afterMove, refsOf(api))
		unittest.AssertNotExistsBean(t, &repo_model.Repository{OwnerID: org3.ID, GroupID: pay.ID, LowerName: "web"})
	})

	t.Run("a repository that needs a target refuses the restore", func(t *testing.T) {
		_, err := RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: pay.ID, At: timeutil.TimeStamp(first.Unix()), Force: true})
		require.ErrorIs(t, err, util.ErrInvalidArgument)
		assert.Equal(t, afterMove, refsOf(api))
		unittest.AssertNotExistsBean(t, &repo_model.Repository{OwnerID: org3.ID, GroupID: pay.ID, LowerName: "web"})
	})

	t.Run("restore", func(t *testing.T) {
		// the newest bundle of legacy records the project
		report, err := RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: pay.ID, Force: true})
		require.NoError(t, err)
		got := byID(report)
		assert.Equal(t, ActionReplace, got[api.ID].Action)
		assert.True(t, got[api.ID].Done)
		assert.Equal(t, backup, refsOf(api))
		assert.True(t, got[web.ID].Done)
		restored := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: got[web.ID].NewRepoID})
		assert.Equal(t, pay.ID, restored.GroupID)
		assert.True(t, restored.IsPrivate)
		assert.Equal(t, webRefs, refsOf(restored))
		assert.True(t, got[legacy.ID].Done)
		assert.False(t, got[moved.ID].Done)
		assert.Equal(t, other.ID, unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: moved.ID}).GroupID)

		// again: the created repositories' names are taken now
		report, err = RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: pay.ID, DryRun: true})
		require.NoError(t, err)
		assert.Contains(t, byID(report)[web.ID].Reason, "is taken")
	})

	t.Run("missing project", func(t *testing.T) {
		gone, err := repo_model.CreateRepoGroup(ctx, org3, "gone", "")
		require.NoError(t, err)
		ops := create("ops", gone)
		opsRefs := refsOf(ops)
		require.NoError(t, repo_service.DeleteRepositoryDirectly(ctx, ops.ID, repo_service.DeleteRepositoryOpts{}))
		require.NoError(t, repo_service.DeleteRepoGroup(ctx, org3, gone))

		report, err := RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: gone.ID, DryRun: true})
		require.NoError(t, err)
		assert.Equal(t, "the project is gone: give a target project", byID(report)[ops.ID].Reason)
		_, err = RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: gone.ID})
		require.ErrorIs(t, err, util.ErrInvalidArgument)

		report, err = RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: gone.ID, TargetGroupID: other.ID})
		require.NoError(t, err)
		e := byID(report)[ops.ID]
		assert.Equal(t, "org3/other/ops", e.Target)
		restored := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: e.NewRepoID})
		assert.Equal(t, other.ID, restored.GroupID)
		assert.Equal(t, opsRefs, refsOf(restored))

		_, err = RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: gone.ID, TargetGroupID: 1 << 40})
		require.ErrorIs(t, err, util.ErrNotExist)
	})

	t.Run("refusals", func(t *testing.T) {
		_, err := RestoreProject(ctx, admin, ProjectRestoreOptions{})
		require.ErrorIs(t, err, util.ErrInvalidArgument)
		_, err = RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: 1 << 40, DryRun: true})
		require.ErrorIs(t, err, util.ErrNotExist)
	})
}
