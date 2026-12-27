// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repobundle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type projectRestoreEnv struct {
	t           *testing.T
	ctx         context.Context
	start       time.Time
	admin, org3 *user_model.User
}

// newProjectRestoreEnv points the backups storage at a temporary directory and mocks the clock at start.
func newProjectRestoreEnv(t *testing.T) *projectRestoreEnv {
	require.NoError(t, unittest.PrepareTestDatabase())
	s, err := storage.NewStorage(setting.LocalStorageType, &setting.Storage{Path: t.TempDir()})
	require.NoError(t, err)
	t.Cleanup(test.MockVariableValue(&storage.Backups, s))
	t.Cleanup(timeutil.MockUnset)
	e := &projectRestoreEnv{
		t: t, ctx: audit_model.WithSystem(t.Context(), "test"), start: time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC),
		admin: unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1}),
		org3:  unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3}),
	}
	timeutil.MockSet(e.start)
	return e
}

// commit adds a commit on main of repo to branch and returns it.
func (e *projectRestoreEnv) commit(repo *repo_model.Repository, branch string) string {
	t := e.t
	t.Helper()
	env := []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com"}
	run := func(args ...string) string {
		stdout, stderr, err := git.NewCommand(e.ctx).AddArguments(git.ToTrustedCmdArgs(args)...).RunStdString(&git.RunOpts{Dir: repo.RepoPath(), Env: env})
		require.NoError(t, err, stderr)
		return strings.TrimSpace(stdout)
	}
	tree := run("mktree")
	args := []string{"commit-tree", tree, "-m", util.CryptoRandomString(8)}
	if parent, _, err := git.NewCommand(e.ctx, "rev-parse", "--verify", "-q", "refs/heads/main").RunStdString(&git.RunOpts{Dir: repo.RepoPath()}); err == nil {
		args = append(args, "-p", strings.TrimSpace(parent))
	}
	sha := run(args...)
	run("update-ref", "refs/heads/"+branch, sha)
	return sha
}

// create makes a repository of org3 in group with one commit and exports its bundle.
func (e *projectRestoreEnv) create(name string, group *repo_model.RepoGroup) *repo_model.Repository {
	t := e.t
	t.Helper()
	repo, err := repo_service.CreateRepositoryDirectly(e.ctx, e.admin, e.org3, repo_service.CreateRepoOptions{
		Name: name, GroupID: group.ID, DefaultBranch: "main", ObjectFormatName: git.Sha1ObjectFormat.Name(),
	})
	require.NoError(t, err)
	e.commit(repo, "main")
	_, err = Export(e.ctx, repo)
	require.NoError(t, err)
	return repo
}

func (e *projectRestoreEnv) refsOf(repo *repo_model.Repository) map[string]string {
	e.t.Helper()
	refs, err := readRefs(e.ctx, repo.RepoPath())
	require.NoError(e.t, err)
	return refs
}

func (e *projectRestoreEnv) project(name string) *repo_model.RepoGroup {
	e.t.Helper()
	group, err := repo_model.CreateRepoGroup(e.ctx, e.org3, name, "")
	require.NoError(e.t, err)
	return group
}

func (e *projectRestoreEnv) delete(repo *repo_model.Repository) {
	e.t.Helper()
	require.NoError(e.t, repo_service.DeleteRepositoryDirectly(e.ctx, repo.ID, repo_service.DeleteRepositoryOpts{}))
}

func byID(r *ProjectRestoreReport) map[int64]*ProjectRestoreEntry {
	m := map[int64]*ProjectRestoreEntry{}
	for _, e := range r.Repos {
		m[e.RepoID] = e
	}
	return m
}

func TestRestoreProject(t *testing.T) {
	e := newProjectRestoreEnv(t)
	ctx, start, admin, org3 := e.ctx, e.start, e.admin, e.org3
	commit, create, refsOf := e.commit, e.create, e.refsOf
	pay, other := e.project("pay"), e.project("other")
	var err error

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
		assert.True(t, got[legacy.ID].RefusesRun)
		assert.False(t, got[api.ID].RefusesRun) // a plain skip
		assert.Contains(t, strings.Join(report.Lines(), "\n"), "give a target project (refuses the run)")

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
		unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "repo.repository.created", RepoID: restored.ID})
		unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "repo.repository.restored_from_bundle", RepoID: restored.ID})
		unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "repo.repository.restored_from_bundle", RepoID: api.ID})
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
		assert.Contains(t, err.Error(), "nothing restored")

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

func TestRestoreProjectEdges(t *testing.T) {
	e := newProjectRestoreEnv(t)
	ctx, admin, org3 := e.ctx, e.admin, e.org3
	org6 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 6})
	dryRun := func(opts ProjectRestoreOptions) map[int64]*ProjectRestoreEntry {
		t.Helper()
		opts.DryRun = true
		report, err := RestoreProject(ctx, admin, opts)
		require.NoError(t, err)
		return byID(report)
	}

	t.Run("in the trash, moved to another organization", func(t *testing.T) {
		group := e.project("edge1")
		trashed, gone := e.create("trashed", group), e.create("gone", group)
		require.NoError(t, repo_service.TrashRepository(ctx, admin, trashed))
		require.NoError(t, repo_service.TransferOwnership(ctx, admin, org6, gone, nil))
		got := dryRun(ProjectRestoreOptions{GroupID: group.ID, Force: true})
		assert.Equal(t, "in the trash", got[trashed.ID].Reason)
		assert.Equal(t, "lives at org6/gone now: not moved", got[gone.ID].Reason)
	})

	t.Run("project moved to another organization", func(t *testing.T) {
		group := e.project("edge2")
		kept, deleted := e.create("kept", group), e.create("deleted", group)
		e.delete(deleted)
		_, err := repo_service.TransferRepoGroup(ctx, admin, group, org6)
		require.NoError(t, err)

		got := dryRun(ProjectRestoreOptions{GroupID: group.ID, Force: true})
		assert.Equal(t, ActionSkip, got[kept.ID].Action)
		assert.Contains(t, got[kept.ID].Reason, "another organization")
		assert.Equal(t, "the project now belongs to another organization: give a target project", got[deleted.ID].Reason)
		_, err = RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: group.ID, Force: true})
		require.ErrorIs(t, err, util.ErrInvalidArgument)
		assert.Contains(t, err.Error(), fmt.Sprintf("repository %d: the project now belongs", deleted.ID))

		// a target of another organization than the bundle's is refused
		theirs, err := repo_model.CreateRepoGroup(ctx, org6, "theirs", "")
		require.NoError(t, err)
		got = dryRun(ProjectRestoreOptions{GroupID: group.ID, TargetGroupID: theirs.ID})
		assert.Contains(t, got[deleted.ID].Reason, "the target project belongs to another organization")
		_, err = RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: group.ID, TargetGroupID: theirs.ID})
		require.ErrorIs(t, err, util.ErrInvalidArgument)
		unittest.AssertNotExistsBean(t, &repo_model.Repository{OwnerID: org6.ID, GroupID: theirs.ID, LowerName: "deleted"})

		// one of the bundle's organization takes it; the name is taken in a second one
		ours := e.project("ours")
		got = dryRun(ProjectRestoreOptions{GroupID: group.ID, TargetGroupID: ours.ID})
		assert.Equal(t, ActionCreate, got[deleted.ID].Action)
		assert.Equal(t, "org3/ours/deleted", got[deleted.ID].Target)
		taken := e.project("taken")
		e.create("deleted", taken)
		got = dryRun(ProjectRestoreOptions{GroupID: group.ID, TargetGroupID: taken.ID})
		assert.Equal(t, "the name deleted is taken in org3/taken", got[deleted.ID].Reason)
	})

	t.Run("bundle written in another project", func(t *testing.T) {
		group, before := e.project("edge3"), e.project("before")
		wander := e.create("wander", before)
		timeutil.MockSet(e.start.Add(25 * time.Hour))
		require.NoError(t, repo_service.MoveRepository(ctx, admin, wander, group.ID))
		wander = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: wander.ID})
		e.commit(wander, "main")
		_, err := Export(ctx, wander)
		require.NoError(t, err)

		at := timeutil.TimeStamp(e.start.Add(time.Hour).Unix())
		assert.Equal(t, "not in the project at that point", dryRun(ProjectRestoreOptions{GroupID: group.ID, At: at, Force: true})[wander.ID].Reason)
		assert.Equal(t, ActionReplace, dryRun(ProjectRestoreOptions{GroupID: group.ID, Force: true})[wander.ID].Action)
	})

	t.Run("a failure halfway", func(t *testing.T) {
		group := e.project("edge4")
		one, two := e.create("one", group), e.create("two", group)
		e.delete(one)
		e.delete(two)
		defer test.MockVariableValue(&AfterMoveCheck, func(_ context.Context, repo *repo_model.Repository) error {
			if repo.Name == "two" {
				return errors.New("disk full")
			}
			return nil
		})()
		_, err := RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: group.ID})
		require.ErrorContains(t, err, "disk full")
		assert.Contains(t, err.Error(), "so far:")
		assert.Contains(t, err.Error(), "create org3/edge4/one")
		unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{OwnerID: org3.ID, GroupID: group.ID, LowerName: "one"})
		unittest.AssertNotExistsBean(t, &repo_model.Repository{OwnerID: org3.ID, GroupID: group.ID, LowerName: "two"})
	})

	t.Run("a repository that left the project before the lock is not filled", func(t *testing.T) {
		group, elsewhere := e.project("edge5"), e.project("elsewhere")
		repo := e.create("racer", group)
		before := e.refsOf(repo)
		require.NoError(t, repo_service.MoveRepository(ctx, admin, repo, elsewhere.ID))
		_, err := apply(ctx, admin, repo, nil, group, "", t.TempDir(), &repo_model.RepoBundle{}, true)
		require.ErrorIs(t, err, errMoved)
		assert.Equal(t, before, e.refsOf(unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})))
	})

	t.Run("the organization in the trash", func(t *testing.T) {
		group := e.project("edge6")
		deleted := e.create("deleted", group)
		e.delete(deleted)
		_, err := db.GetEngine(ctx).Exec("UPDATE `user` SET trashed_unix = 1 WHERE id = ?", org3.ID)
		require.NoError(t, err)
		defer func() {
			_, err := db.GetEngine(ctx).Exec("UPDATE `user` SET trashed_unix = 0 WHERE id = ?", org3.ID)
			require.NoError(t, err)
		}()
		assert.Equal(t, fmt.Sprintf("the organization of project %d is gone or in the trash", group.ID), dryRun(ProjectRestoreOptions{GroupID: group.ID})[deleted.ID].Reason)
		_, err = RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: group.ID})
		require.ErrorIs(t, err, util.ErrInvalidArgument)
	})

	t.Run("the project moves to another organization during the chain checks", func(t *testing.T) {
		group := e.project("edge7")
		first, second := e.create("first", group), e.create("second", group)
		e.delete(second)
		defer func() {
			_, err := db.GetEngine(ctx).Exec("UPDATE repo_group SET owner_id = ? WHERE id = ?", org3.ID, group.ID)
			require.NoError(t, err)
		}()
		defer test.MockVariableValue(&AfterMoveCheck, func(ctx context.Context, repo *repo_model.Repository) error {
			// transfers, renames and project moves wait for the restore
			ok, _, release, err := globallock.TryLock(ctx, fmt.Sprintf("repo_working_%d", repo.ID))
			require.NoError(t, err)
			if ok {
				release()
				return errors.New("the working lock isn't held")
			}
			_, err = db.GetEngine(ctx).Exec("UPDATE repo_group SET owner_id = ? WHERE id = ?", org6.ID, group.ID)
			return err
		})()
		report, err := RestoreProject(ctx, admin, ProjectRestoreOptions{GroupID: group.ID, Force: true})
		require.ErrorIs(t, err, util.ErrInvalidArgument)
		assert.Contains(t, err.Error(), fmt.Sprintf("repository %d: the project now belongs to another organization", second.ID))
		assert.Contains(t, err.Error(), "so far:")
		got := byID(report)
		assert.True(t, got[first.ID].Done)
		assert.True(t, got[second.ID].RefusesRun)
		unittest.AssertNotExistsBean(t, &repo_model.Repository{LowerName: "second", GroupID: group.ID})
	})
}
