// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"errors"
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
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/services/repobundle"
	"forgejo.org/services/secretpurge"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func stepOf(t *testing.T, report *secretpurge.Report, name string) *secretpurge.Step {
	t.Helper()
	for _, s := range report.Steps {
		if s.Name == name {
			return s
		}
	}
	require.Failf(t, "no step", "%s", name)
	return nil
}

// failingDelete is a bundle store that can't delete.
type failingDelete struct{ storage.ObjectStorage }

func (failingDelete) Delete(string) error { return errors.New("storage down") }

// bundleHas reports whether the bundle file holds object.
func bundleHas(t *testing.T, file, object string) bool {
	t.Helper()
	dir := t.TempDir()
	gitInput(t, dir, "", "init", "--quiet", "--bare")
	gitInput(t, dir, "", "fetch", "--quiet", file, "+refs/*:refs/bundle/*")
	return gitHas(dir, object)
}

func TestSecretPurge(t *testing.T) {
	cacheDir := t.TempDir()
	defer test.MockVariableValue(&setting.GitCache.Enabled, true)()
	defer test.MockVariableValue(&setting.GitCache.Path, cacheDir)()
	defer test.MockVariableValue(&setting.GitCache.MaxSize, int64(1<<30))()
	defer test.MockVariableValue(&setting.GitCache.MaxAge, time.Hour)()

	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		ctx := t.Context()
		token := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteAdmin, auth_model.AccessTokenScopeWriteRepository)
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
		dir := repo.RepoPath()
		gitInput(t, dir, "", "config", "core.logAllRefUpdates", "always")
		// a commit with a file, on its own tree
		secretCommit := func(content string) (string, string) {
			blob := gitInput(t, dir, content, "hash-object", "-w", "--stdin")
			tree := gitInput(t, dir, fmt.Sprintf("100644 blob %s\tleak.txt\n", blob), "mktree")
			return gitInput(t, dir, "", "commit-tree", "-p", "master", "-m", "leak", tree), blob
		}

		// reachable only from a reflog: the branch was reset after the commit
		reflogCommit, reflogBlob := secretCommit("reflog secret " + strings.Repeat("r", 20))
		gitInput(t, dir, "", "update-ref", "refs/heads/leak", reflogCommit)
		gitInput(t, dir, "", "update-ref", "refs/heads/leak", "master")
		// reachable only from a merge queue build branch
		trialCommit, trialBlob := secretCommit("trial secret " + strings.Repeat("t", 20))
		trialRef := "refs/heads/merge-queue/master/7"
		gitInput(t, dir, "", "update-ref", trialRef, trialCommit)
		// in an old, kept pack only
		oldBlob := gitInput(t, dir, "old pack secret "+strings.Repeat("p", 20), "hash-object", "-w", "--stdin")
		packName := gitInput(t, dir, oldBlob+"\n", "pack-objects", "--quiet", "objects/pack/pack")
		keep := filepath.Join(dir, "objects", "pack", "pack-"+packName+".keep")
		require.NoError(t, os.WriteFile(keep, nil, 0o644))
		gitInput(t, dir, "", "prune-packed")

		objects := []string{reflogCommit, reflogBlob, trialCommit, trialBlob, oldBlob}
		for _, o := range objects {
			require.True(t, gitHas(dir, o))
		}
		purge := func(opts api.SecretPurgeOption, status int) *secretpurge.Report {
			t.Helper()
			req := NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/admin/repos/%d/secret-purge", repo.ID), opts).AddTokenAuth(token)
			resp := MakeRequest(t, req, status)
			report := new(secretpurge.Report)
			if status == http.StatusOK {
				DecodeJSON(t, resp, report)
			}
			return report
		}

		t.Run("dry run by default", func(t *testing.T) {
			since := auditSinceID(t)
			report := purge(api.SecretPurgeOption{Objects: objects}, http.StatusOK)
			assert.True(t, report.DryRun)
			assert.False(t, report.Complete)
			for _, o := range report.Objects {
				assert.False(t, o.Gone, o.ID)
				assert.Empty(t, o.ReferencedBy, o.ID)
			}
			assert.Contains(t, stepOf(t, report, "reflog").Items, "refs/heads/leak")
			assert.Equal(t, []string{trialRef}, stepOf(t, report, "trial_merge_refs").Items)
			assert.Contains(t, stepOf(t, report, "retired_packs").Items, "pack pack-"+packName+" (kept)")
			assert.Contains(t, stepOf(t, report, "snapshots").Note, "no list of snapshots")
			for _, s := range report.Steps {
				assert.False(t, s.Done, s.Name)
			}
			for _, o := range objects {
				assert.True(t, gitHas(dir, o), "a dry run changes nothing")
			}
			assert.FileExists(t, keep)
			e := repoOne(t, since, "repo.objects.purged", repo)
			assert.Equal(t, true, auditData(t, e)["dry_run"])
		})

		t.Run("an object a branch reaches stays", func(t *testing.T) {
			master := gitInput(t, dir, "", "rev-parse", "master")
			report := purge(api.SecretPurgeOption{Objects: []string{master}}, http.StatusOK)
			require.Len(t, report.Objects, 1)
			assert.Contains(t, report.Objects[0].ReferencedBy, "refs/heads/master")
		})

		t.Run("refused", func(t *testing.T) {
			purge(api.SecretPurgeOption{Objects: []string{"abc"}}, http.StatusUnprocessableEntity)
			purge(api.SecretPurgeOption{Objects: []string{}}, http.StatusUnprocessableEntity)
			MakeRequest(t, NewRequestWithJSON(t, "POST", "/api/v1/admin/repos/99999/secret-purge", api.SecretPurgeOption{Objects: objects}).AddTokenAuth(token), http.StatusNotFound)
			userToken := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteAdmin, auth_model.AccessTokenScopeWriteRepository)
			MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/admin/repos/%d/secret-purge", repo.ID), api.SecretPurgeOption{Objects: objects}).AddTokenAuth(userToken), http.StatusForbidden)
		})

		dryRunOff := false
		t.Run("not while a move runs", func(t *testing.T) {
			move := &repo_model.RepoMove{RepoID: repo.ID, Active: repo.ID, State: repo_model.RepoMoveCopying, TargetShare: "p-1", TargetFolder: "1.git"}
			require.NoError(t, db.Insert(ctx, move))
			defer func() {
				_, err := db.DeleteByID[repo_model.RepoMove](ctx, move.ID)
				require.NoError(t, err)
			}()
			report := purge(api.SecretPurgeOption{Objects: objects}, http.StatusOK)
			assert.Contains(t, stepOf(t, report, "storage_move").Note, "being moved")
			purge(api.SecretPurgeOption{Objects: objects, DryRun: &dryRunOff}, http.StatusConflict)
			for _, o := range objects {
				assert.True(t, gitHas(dir, o), "nothing was removed")
			}
		})

		t.Run("not without its audit entry", func(t *testing.T) {
			defer test.MockVariableValue(&audit_model.InsertEntry, func(context.Context, *audit_model.Entry) error { return errors.New("audit down") })()
			purge(api.SecretPurgeOption{Objects: objects, DryRun: &dryRunOff}, http.StatusInternalServerError)
			for _, o := range objects {
				assert.True(t, gitHas(dir, o), "nothing was removed")
			}
			assert.FileExists(t, keep)
		})

		t.Run("purge", func(t *testing.T) {
			// the kept old copy of a done move holds the objects too
			kept := &repo_model.RepoMove{
				RepoID: repo.ID, State: repo_model.RepoMoveDone, SourceFolder: "old-place/repo1.git", TargetShare: "p-1",
				TargetFolder: "1.git", RetainUntil: timeutil.TimeStampNow().Add(3600),
			}
			require.NoError(t, db.Insert(ctx, kept))
			_, err := db.GetEngine(ctx).Exec("UPDATE repo_move SET active = ? WHERE id = ?", -kept.ID, kept.ID)
			require.NoError(t, err)
			keptDir := filepath.Join(setting.RepoRootPath, ".repo-moves", fmt.Sprintf("%d.git", kept.ID))
			gitInput(t, filepath.Dir(dir), "", "clone", "--quiet", "--mirror", dir, keptDir)
			require.True(t, gitHas(keptDir, trialBlob))
			// a cached pack of a clone and a stored archive hold them as well
			cloneURL, _ := url.Parse(u.String())
			cloneURL.Path = "/user2/repo1.git"
			require.NoError(t, git.Clone(ctx, cloneURL.String(), filepath.Join(t.TempDir(), "clone"), git.CloneRepoOptions{Bare: true}))
			cachedPacks := func() []string {
				matches, err := filepath.Glob(filepath.Join(cacheDir, fmt.Sprint(repo.ID), "*.pack"))
				require.NoError(t, err)
				return matches
			}
			require.NotEmpty(t, cachedPacks())
			MakeRequest(t, NewRequest(t, "GET", "/api/v1/repos/user2/repo1/archive/"+trialCommit+".zip").AddTokenAuth(token), http.StatusOK)
			require.NotZero(t, unittest.GetCount(t, &repo_model.RepoArchiver{RepoID: repo.ID}))

			// and a bundle written while the merge queue branch held the trial commit
			backups := mockBackups(t)
			bundle, err := repobundle.Export(ctx, repo)
			require.NoError(t, err)
			bundleFile := filepath.Join(backups, bundle.Path)
			require.True(t, bundleHas(t, bundleFile, trialBlob))

			since := auditSinceID(t)
			text, extra := private.SecretPurge(ctx, private.SecretPurgeParams{Repo: repo.FullName(), Objects: objects})
			require.NoError(t, extra.Error)
			assert.Contains(t, text, `"dry_run":true`, "the command only reports without --run")

			// a bundle that can't be deleted leaves the purge unfinished
			s := storage.Backups
			restore := test.MockVariableValue(&repobundle.Store, func() storage.ObjectStorage { return failingDelete{s} })
			report := purge(api.SecretPurgeOption{Objects: objects, DryRun: &dryRunOff, DropExportChains: true}, http.StatusOK)
			restore()
			assert.False(t, report.DryRun)
			assert.False(t, report.Complete)
			chains := stepOf(t, report, "export_chains")
			assert.False(t, chains.Done)
			assert.Contains(t, chains.Note, "could not be deleted")
			assert.FileExists(t, bundleFile)
			unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: bundle.ID})
			for _, o := range report.Objects {
				assert.True(t, o.Gone, o.ID)
			}
			for _, o := range objects {
				assert.False(t, gitHas(dir, o), "%s is gone", o)
			}
			assert.NoFileExists(t, keep)
			for _, name := range []string{"reflog", "trial_merge_refs", "retired_packs"} {
				assert.True(t, stepOf(t, report, name).Done, name)
			}
			assert.Empty(t, gitInput(t, dir, "", "for-each-ref", trialRef))
			assert.Empty(t, cachedPacks())
			assert.Zero(t, unittest.GetCount(t, &repo_model.RepoArchiver{RepoID: repo.ID}))
			assert.NoDirExists(t, keptDir)
			assert.Contains(t, stepOf(t, report, "kept_move_copies").Items, fmt.Sprint(kept.ID))
			assert.NotEmpty(t, gitInput(t, dir, "", "rev-parse", "master"), "branches stay")

			// again with a working bundle store: the bundle is gone, and a new one doesn't hold the objects
			report = purge(api.SecretPurgeOption{Objects: objects, DryRun: &dryRunOff, DropExportChains: true}, http.StatusOK)
			assert.True(t, report.Complete)
			assert.True(t, stepOf(t, report, "export_chains").Done)
			assert.NoFileExists(t, bundleFile)
			unittest.AssertNotExistsBean(t, &repo_model.RepoBundle{ID: bundle.ID})
			next, err := repobundle.Export(ctx, repo)
			require.NoError(t, err)
			assert.False(t, bundleHas(t, filepath.Join(backups, next.Path), trialBlob))

			entries := auditActions(t, since, "repo.objects.purged")
			require.Len(t, entries, 3)
			data := auditData(t, entries[1])
			assert.Equal(t, false, data["dry_run"])
			assert.Contains(t, data["objects"], oldBlob)
			finished := auditActions(t, since, "repo.objects.purge_finished")
			require.Len(t, finished, 2)
			assert.Equal(t, false, auditData(t, finished[0])["complete"])
			data = auditData(t, finished[1])
			assert.Equal(t, true, data["complete"])
			assert.Equal(t, map[string]any{"bundles_deleted": float64(1)}, data["counts"])
		})
	})
}
