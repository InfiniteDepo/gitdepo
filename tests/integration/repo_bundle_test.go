// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	"forgejo.org/services/repobundle"
	"forgejo.org/tests"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mockBackups points the backups storage at a fresh local directory.
func mockBackups(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	s, err := storage.NewStorage(setting.LocalStorageType, &setting.Storage{Path: dir})
	require.NoError(t, err)
	t.Cleanup(test.MockVariableValue(&storage.Backups, s))
	t.Cleanup(test.MockVariableValue(&setting.Backups.Enabled, true))
	return dir
}

func bundleRefs(t *testing.T, repoPath string) map[string]string {
	t.Helper()
	stdout, _, err := git.NewCommand(t.Context(), "for-each-ref", "--format=%(objectname) %(refname)", "refs/heads/", "refs/tags/").
		RunStdString(&git.RunOpts{Dir: repoPath})
	require.NoError(t, err)
	refs := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		if sha, ref, ok := strings.Cut(line, " "); ok {
			refs[ref] = sha
		}
	}
	return refs
}

func TestRepoBundleExportRestore(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		dir := mockBackups(t)
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{Files: forgery.FilesInit{Readme: "Default"}})
		start := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
		defer timeutil.MockUnset()
		at := func(day int) time.Time { return start.Add(time.Duration(day) * 24 * time.Hour) }

		u.Path = repo.FullName() + ".git"
		u.User = url.UserPassword(user2.Name, userPassword)
		clone := t.TempDir()
		require.NoError(t, git.Clone(t.Context(), u.String(), clone, git.CloneRepoOptions{}))
		doGitSetRemoteURL(clone, "origin", u)(t)
		push := func(args ...string) {
			generateCommitWithNewData(t, 64, clone, "user2@example.com", "User Two", "data-")
			gitIn(t, clone, append([]string{"push", "origin"}, args...)...)
		}
		exportErr := func(day int) (*repo_model.RepoBundle, error) {
			t.Helper()
			timeutil.MockSet(at(day))
			reloaded := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
			return repobundle.Export(db.DefaultContext, reloaded)
		}
		export := func(day int) *repo_model.RepoBundle {
			t.Helper()
			b, err := exportErr(day)
			require.NoError(t, err)
			return b
		}

		// day 0: full; nothing is due later that day
		push("main")
		full := export(0)
		require.NotNil(t, full)
		assert.True(t, full.IsFull())
		assert.Equal(t, bundleRefs(t, repo.RepoPath()), full.Refs)
		assert.FileExists(t, filepath.Join(dir, full.Path))
		_, err := exportErr(0)
		require.ErrorIs(t, err, repobundle.ErrNotDue)

		// day 1: a push and a new branch with a commit of its own, an incremental bundle with prerequisites
		push("main")
		gitIn(t, clone, "checkout", "-b", "feature")
		push("feature")
		inc := export(1)
		require.NotNil(t, inc)
		assert.Equal(t, full.ID, inc.FullID)
		assert.NotEmpty(t, inc.Path)
		assert.Equal(t, bundleRefs(t, repo.RepoPath()), inc.Refs)
		stdout, _, gerr := git.NewCommand(t.Context(), "bundle", "list-heads").AddDynamicArguments(filepath.Join(dir, inc.Path)).
			RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
		require.NoError(t, gerr)
		assert.Contains(t, stdout, "refs/heads/feature")
		// not a full bundle again: it needs the tip of the full one
		data, rerr := os.ReadFile(filepath.Join(dir, inc.Path))
		require.NoError(t, rerr)
		header, _, _ := strings.Cut(string(data), "\n\n")
		assert.Contains(t, header, "\n-"+full.Refs["refs/heads/main"])

		// day 2: no change, nothing is written
		_, err = exportErr(2)
		require.ErrorIs(t, err, repobundle.ErrNotDue)

		// day 3: a branch at a known commit and the feature branch deleted: only the refs change
		gitIn(t, clone, "push", "origin", "main:refs/heads/copy", ":feature")
		refsOnly := export(3)
		require.NotNil(t, refsOnly)
		assert.Empty(t, refsOnly.Path)
		assert.Contains(t, refsOnly.Refs, "refs/heads/copy")
		assert.NotContains(t, refsOnly.Refs, "refs/heads/feature")

		// day 4: an annotated tag
		gitIn(t, clone, "tag", "-a", "v1", "-m", "v1")
		gitIn(t, clone, "push", "origin", "v1")
		tagged := export(4)
		require.NotNil(t, tagged)
		assert.Contains(t, tagged.Refs, "refs/tags/v1")

		// day 8: the chain is a week old, a new full bundle
		push("main")
		full2 := export(8)
		require.NotNil(t, full2)
		assert.True(t, full2.IsFull())

		timeutil.MockUnset()
		admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		for i, b := range []*repo_model.RepoBundle{full, inc, refsOnly, tagged, full2} {
			t.Run(fmt.Sprintf("restore to bundle %d", b.ID), func(t *testing.T) {
				restored, got, err := repobundle.Restore(ctx, admin, repobundle.RestoreOptions{
					SourceRepoID: repo.ID, BundleID: b.ID, OwnerName: user2.Name, RepoName: fmt.Sprintf("restored-%d", i),
				})
				require.NoError(t, err)
				assert.Equal(t, b.ID, got.ID)
				assert.Equal(t, b.Refs, bundleRefs(t, restored.RepoPath()))
				restored = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: restored.ID})
				assert.False(t, restored.IsEmpty)
				assert.True(t, restored.IsPrivate)
				assert.Equal(t, "main", restored.DefaultBranch)
				branches, err := git_model.FindBranchNames(db.DefaultContext, git_model.FindBranchOptions{
					RepoID: restored.ID, IsDeletedBranch: optional.Some(false), ListOptions: db.ListOptionsAll,
				})
				require.NoError(t, err)
				var want []string
				for ref := range b.Refs {
					if name, ok := strings.CutPrefix(ref, git.BranchPrefix); ok {
						want = append(want, name)
					}
				}
				assert.ElementsMatch(t, want, branches)
			})
		}

		t.Run("restore to a date", func(t *testing.T) {
			restored, got, err := repobundle.Restore(ctx, admin, repobundle.RestoreOptions{
				SourceRepoID: repo.ID, At: timeutil.TimeStamp(at(3).Add(time.Hour).Unix()), OwnerName: user2.Name, RepoName: "restored-date",
			})
			require.NoError(t, err)
			assert.Equal(t, refsOnly.ID, got.ID)
			assert.Equal(t, refsOnly.Refs, bundleRefs(t, restored.RepoPath()))

			_, _, err = repobundle.Restore(ctx, admin, repobundle.RestoreOptions{
				SourceRepoID: repo.ID, At: timeutil.TimeStamp(at(-1).Unix()), OwnerName: user2.Name, RepoName: "restored-none",
			})
			require.ErrorIs(t, err, util.ErrNotExist)
		})

		t.Run("not over a non-empty repository without force", func(t *testing.T) {
			before := bundleRefs(t, repo.RepoPath())
			_, _, err := repobundle.Restore(ctx, admin, repobundle.RestoreOptions{
				SourceRepoID: repo.ID, BundleID: inc.ID, OwnerName: user2.Name, RepoName: repo.Name,
			})
			require.ErrorIs(t, err, repobundle.ErrNotEmpty)
			assert.Equal(t, before, bundleRefs(t, repo.RepoPath()))

			_, _, err = repobundle.Restore(ctx, admin, repobundle.RestoreOptions{
				SourceRepoID: repo.ID, BundleID: inc.ID, OwnerName: user2.Name, RepoName: repo.Name, Force: true,
			})
			require.NoError(t, err)
			assert.Equal(t, inc.Refs, bundleRefs(t, repo.RepoPath()))
			unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "repo.repository.restored_from_bundle", RepoID: repo.ID})
		})

		t.Run("into an empty repository", func(t *testing.T) {
			empty := forgery.CreateRepository(t, user2, nil)
			_, _, err := repobundle.Restore(ctx, admin, repobundle.RestoreOptions{
				SourceRepoID: repo.ID, OwnerName: user2.Name, RepoName: empty.Name,
			})
			require.NoError(t, err)
			assert.Equal(t, full2.Refs, bundleRefs(t, empty.RepoPath()))
		})

		t.Run("a corrupt bundle is refused", func(t *testing.T) {
			file := filepath.Join(dir, inc.Path)
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			defer func() { require.NoError(t, os.WriteFile(file, data, 0o644)) }()
			broken := append([]byte{}, data...)
			broken[len(broken)-10] ^= 0xff
			require.NoError(t, os.WriteFile(file, broken, 0o644))

			_, _, err = repobundle.Restore(ctx, admin, repobundle.RestoreOptions{
				SourceRepoID: repo.ID, BundleID: tagged.ID, OwnerName: user2.Name, RepoName: "restored-corrupt",
			})
			require.True(t, repobundle.IsErrCorrupt(err), err)
			assert.Contains(t, err.Error(), "checksum")
			unittest.AssertNotExistsBean(t, &repo_model.Repository{OwnerID: user2.ID, LowerName: "restored-corrupt"})

			// a checksum that matches a damaged file: git refuses it
			sum, size := inc.SHA256, inc.Size
			defer func() {
				_, err := db.GetEngine(db.DefaultContext).ID(inc.ID).Update(&repo_model.RepoBundle{SHA256: sum, Size: size})
				require.NoError(t, err)
			}()
			truncated := data[:len(data)/2]
			require.NoError(t, os.WriteFile(file, truncated, 0o644))
			_, err = db.GetEngine(db.DefaultContext).ID(inc.ID).Update(&repo_model.RepoBundle{SHA256: fmt.Sprintf("%x", sha256.Sum256(truncated)), Size: int64(len(truncated))})
			require.NoError(t, err)
			_, _, err = repobundle.Restore(ctx, admin, repobundle.RestoreOptions{
				SourceRepoID: repo.ID, BundleID: tagged.ID, OwnerName: user2.Name, RepoName: "restored-corrupt",
			})
			require.True(t, repobundle.IsErrCorrupt(err), err)
			assert.Contains(t, err.Error(), "git bundle")
			unittest.AssertNotExistsBean(t, &repo_model.Repository{OwnerID: user2.ID, LowerName: "restored-corrupt"})
		})

		t.Run("API", func(t *testing.T) {
			adminToken := getUserToken(t, admin.Name, auth_model.AccessTokenScopeWriteAdmin)
			req := NewRequestf(t, "GET", "/api/v1/admin/repo-bundles?repo_id=%d", repo.ID).AddTokenAuth(adminToken)
			var list []*api.RepoBundle
			DecodeJSON(t, MakeRequest(t, req, http.StatusOK), &list)
			require.Len(t, list, 5)
			assert.Equal(t, inc.Refs, list[1].Refs)

			userToken := getUserToken(t, user2.Name, auth_model.AccessTokenScopeWriteAdmin)
			opts := api.RestoreRepoBundleOption{SourceRepoID: repo.ID, BundleID: tagged.ID, Owner: user2.Name, Name: "restored-api"}
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/admin/repo-bundles/restore", opts).AddTokenAuth(userToken), http.StatusForbidden)

			var restored api.Repository
			DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/admin/repo-bundles/restore", opts).AddTokenAuth(adminToken), http.StatusCreated), &restored)
			assert.Equal(t, user2.Name+"/restored-api", restored.FullName)
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/admin/repo-bundles/restore", opts).AddTokenAuth(adminToken), http.StatusConflict)
		})
	})
}

func TestRepoBundleSkipsMovingRepo(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	mockBackups(t)
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	move := &repo_model.RepoMove{RepoID: repo.ID, Active: repo.ID, State: repo_model.RepoMoveCopying}
	require.NoError(t, db.Insert(db.DefaultContext, move))

	_, err := repobundle.Export(db.DefaultContext, repo)
	require.ErrorIs(t, err, repobundle.ErrBusy)
	unittest.AssertNotExistsBean(t, &repo_model.RepoBundle{RepoID: repo.ID})

	// once the move ended, the next run writes it
	_, err = db.GetEngine(db.DefaultContext).ID(move.ID).Cols("active", "state").Update(&repo_model.RepoMove{Active: -move.ID, State: repo_model.RepoMoveDone})
	require.NoError(t, err)
	b, err := repobundle.Export(db.DefaultContext, repo)
	require.NoError(t, err)
	assert.True(t, b.IsFull())
	unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{RepoID: repo.ID})
}

func TestRepoBundleRetention(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	dir := mockBackups(t)
	defer test.MockVariableValue(&setting.Backups.RetentionWeeks, 2)()
	defer timeutil.MockUnset()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	start := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)

	// a full bundle a week, with a refs-only incremental each: the refs change without new objects
	var fulls []*repo_model.RepoBundle
	for week := range 4 {
		timeutil.MockSet(start.Add(time.Duration(week) * 7 * 24 * time.Hour))
		b, err := repobundle.Export(db.DefaultContext, repo)
		require.NoError(t, err)
		require.NotNil(t, b)
		require.True(t, b.IsFull())
		fulls = append(fulls, b)
		timeutil.MockSet(start.Add(time.Duration(week)*7*24*time.Hour + 24*time.Hour))
		gitIn(t, repo.RepoPath(), "branch", "-f", fmt.Sprintf("week-%d", week), "master")
		inc, err := repobundle.Export(db.DefaultContext, repo)
		require.NoError(t, err)
		require.NotNil(t, inc)
		require.Equal(t, b.ID, inc.FullID)
	}

	// at the start of week 4, with two weeks kept: the chains of weeks 0 and 1 end before the cutoff
	timeutil.MockSet(start.Add(4 * 7 * 24 * time.Hour))
	require.NoError(t, repobundle.DeleteExpired(db.DefaultContext))
	for i, full := range fulls {
		if i < 2 {
			unittest.AssertNotExistsBean(t, &repo_model.RepoBundle{ID: full.ID})
			unittest.AssertNotExistsBean(t, &repo_model.RepoBundle{FullID: full.ID})
			assert.NoFileExists(t, filepath.Join(dir, full.Path))
		} else {
			unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: full.ID})
			unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{FullID: full.ID})
			assert.FileExists(t, filepath.Join(dir, full.Path))
		}
	}

	// long after: the newest chain of a live repository stays, whatever its age
	timeutil.MockSet(start.Add(52 * 7 * 24 * time.Hour))
	require.NoError(t, repobundle.DeleteExpired(db.DefaultContext))
	unittest.AssertNotExistsBean(t, &repo_model.RepoBundle{ID: fulls[2].ID})
	unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: fulls[3].ID})
	assert.FileExists(t, filepath.Join(dir, fulls[3].Path))
}

func TestRepoBundleRestoreGuards(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		mockBackups(t)
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{Files: forgery.FilesInit{Readme: "Default"}})
		b, err := repobundle.Export(db.DefaultContext, repo)
		require.NoError(t, err)
		restore := func(name string, force bool) error {
			_, _, err := repobundle.Restore(ctx, admin, repobundle.RestoreOptions{
				SourceRepoID: repo.ID, OwnerName: user2.Name, RepoName: name, Force: force,
			})
			return err
		}
		// commitIn makes a commit in a bare repository and returns it
		commitIn := func(dir string) string {
			tree := gitIn(t, dir, "mktree")
			return gitIn(t, dir, "commit-tree", tree, "-m", "pushed meanwhile")
		}

		t.Run("a ref pushed after the emptiness check is kept", func(t *testing.T) {
			target := forgery.CreateRepository(t, user2, nil)
			var pushed string
			defer test.MockVariableValue(&repobundle.AfterEmptyCheck, func(_ context.Context, r *repo_model.Repository) {
				pushed = commitIn(r.RepoPath())
				gitIn(t, r.RepoPath(), "update-ref", "refs/heads/intruder", pushed)
			})()
			require.NoError(t, restore(target.Name, false))
			refs := bundleRefs(t, target.RepoPath())
			assert.Equal(t, pushed, refs["refs/heads/intruder"])
			assert.Equal(t, b.Refs["refs/heads/main"], refs["refs/heads/main"])
		})

		t.Run("a ref pushed after the emptiness check is not overwritten", func(t *testing.T) {
			target := forgery.CreateRepository(t, user2, nil)
			var pushed string
			defer test.MockVariableValue(&repobundle.AfterEmptyCheck, func(_ context.Context, r *repo_model.Repository) {
				pushed = commitIn(r.RepoPath())
				gitIn(t, r.RepoPath(), "update-ref", "refs/heads/main", pushed)
			})()
			require.Error(t, restore(target.Name, false))
			assert.Equal(t, map[string]string{"refs/heads/main": pushed}, bundleRefs(t, target.RepoPath()))
		})

		t.Run("refused in read-only maintenance mode", func(t *testing.T) {
			defer setMaintenance(t, setting.MaintenanceReadOnly, time.Time{})()
			require.ErrorIs(t, restore("restored-maintenance", false), util.ErrPermissionDenied)
			_, extra := private.RestoreRepoBundle(t.Context(), private.RepoBundleRestoreParams{
				Doer: admin.Name, SourceRepoID: repo.ID, Owner: user2.Name, Name: "restored-maintenance",
			})
			require.True(t, extra.HasError())
			unittest.AssertNotExistsBean(t, &repo_model.Repository{OwnerID: user2.ID, LowerName: "restored-maintenance"})
		})

		t.Run("refused into a mirror, an archived or a migrating repository", func(t *testing.T) {
			for _, change := range []func(*repo_model.Repository) string{
				func(r *repo_model.Repository) string { r.IsMirror = true; return "is_mirror" },
				func(r *repo_model.Repository) string { r.IsArchived = true; return "is_archived" },
				func(r *repo_model.Repository) string { r.Status = repo_model.RepositoryBeingMigrated; return "status" },
			} {
				target := forgery.CreateRepository(t, user2, nil)
				col := change(target)
				_, err := db.GetEngine(db.DefaultContext).ID(target.ID).Cols(col).Update(target)
				require.NoError(t, err)
				require.ErrorIs(t, restore(target.Name, true), util.ErrInvalidArgument, col)
				assert.Empty(t, bundleRefs(t, target.RepoPath()), col)
			}
		})

		t.Run("the command line restore names its doer in the audit log", func(t *testing.T) {
			text, extra := private.RestoreRepoBundle(t.Context(), private.RepoBundleRestoreParams{
				Doer: admin.Name, SourceRepoID: repo.ID, Owner: user2.Name, Name: "restored-cli",
			})
			require.False(t, extra.HasError(), extra.UserMsg)
			assert.Contains(t, text, "restored-cli")
			restored := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{OwnerID: user2.ID, LowerName: "restored-cli"})
			e := unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "repo.repository.restored_from_bundle", RepoID: restored.ID})
			assert.Equal(t, "cli", e.ActorType)
			assert.Equal(t, fmt.Sprintf("repo_bundle_restore:%s(%d)", admin.Name, admin.ID), auditData(t, e)["task"])
		})
	})
}
