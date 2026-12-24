// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/json"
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

// blockingSave is a bundle store whose Save waits for release once it started.
type blockingSave struct {
	storage.ObjectStorage
	started, release chan struct{}
}

func (b blockingSave) Save(path string, r io.Reader, size int64) (int64, error) {
	close(b.started)
	<-b.release
	return b.ObjectStorage.Save(path, r, size)
}

// failingDeleteOf is a bundle store that can't delete one path.
type failingDeleteOf struct {
	storage.ObjectStorage
	path string
}

func (f failingDeleteOf) Delete(path string) error {
	if path == f.path {
		return errors.New("storage down")
	}
	return f.ObjectStorage.Delete(path)
}

func TestSecretPurgeBundles(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
		ctx := t.Context()
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
		dir := repo.RepoPath()
		backups := mockBackups(t)
		defer test.MockVariableValue(&setting.Backups.IncrementalInterval, time.Duration(0))()
		leak := func(name string) (string, string) {
			blob := gitInput(t, dir, "bundle secret "+name+strings.Repeat("b", 20), "hash-object", "-w", "--stdin")
			tree := gitInput(t, dir, fmt.Sprintf("100644 blob %s\tleak.txt\n", blob), "mktree")
			commit := gitInput(t, dir, "", "commit-tree", "-p", "master", "-m", "leak", tree)
			gitInput(t, dir, "", "update-ref", "refs/heads/"+name, commit)
			return commit, blob
		}
		purge := func(objects ...string) *secretpurge.Report {
			text, extra := private.SecretPurge(db.DefaultContext, private.SecretPurgeParams{Repo: repo.FullName(), Objects: objects, Run: true, DropExportChains: true})
			if extra.Error != nil {
				return nil
			}
			report := new(secretpurge.Report)
			if json.Unmarshal([]byte(text), report) != nil {
				return nil
			}
			return report
		}

		t.Run("waits for a bundle being written", func(t *testing.T) {
			commit, blob := leak("waits")
			s := storage.Backups
			blocked := blockingSave{s, make(chan struct{}), make(chan struct{})}
			defer test.MockVariableValue(&repobundle.Store, func() storage.ObjectStorage { return blocked })()
			release := sync.OnceFunc(func() { close(blocked.release) })
			defer release() // a failed check must not leave the export holding the bundle lock
			exported := make(chan error, 1)
			go func() {
				_, err := repobundle.Export(db.DefaultContext, repo)
				exported <- err
			}()
			<-blocked.started
			// the history is rewritten while the bundle is uploaded, then purged
			gitInput(t, dir, "", "update-ref", "-d", "refs/heads/waits")
			purged := make(chan *secretpurge.Report, 1)
			go func() { purged <- purge(commit, blob) }()
			select {
			case <-purged:
				require.Fail(t, "the purge ran while a bundle was written")
			case <-time.After(500 * time.Millisecond):
			}
			release()
			require.NoError(t, <-exported)
			report := <-purged
			require.NotNil(t, report)
			assert.True(t, report.Complete)
			bundles, err := repo_model.FindRepoBundles(ctx, repo.ID)
			require.NoError(t, err)
			assert.Empty(t, bundles, "the bundle written meanwhile is deleted")
			assert.False(t, gitHas(dir, blob))
		})

		t.Run("a bundle that can't be deleted keeps a chain", func(t *testing.T) {
			_, blob := leak("chain")
			full, err := repobundle.Export(ctx, repo)
			require.NoError(t, err)
			gitInput(t, dir, "", "update-ref", "refs/heads/chain-3", "refs/heads/chain")
			next := gitInput(t, dir, "", "commit-tree", "-p", "master", "-m", "more", "master^{tree}")
			gitInput(t, dir, "", "update-ref", "refs/heads/chain-2", next)
			inc, err := repobundle.Export(ctx, repo)
			require.NoError(t, err)
			require.Equal(t, full.ID, inc.FullID)
			require.NotEmpty(t, inc.Path)
			// a file no bundle names
			stray := fmt.Sprintf("%d/stray.bundle", repo.ID)
			require.NoError(t, os.WriteFile(filepath.Join(backups, stray), []byte("x"), 0o644))
			gitInput(t, dir, "", "update-ref", "-d", "refs/heads/chain")
			gitInput(t, dir, "", "update-ref", "-d", "refs/heads/chain-3")

			s := storage.Backups
			restore := test.MockVariableValue(&repobundle.Store, func() storage.ObjectStorage { return failingDeleteOf{s, inc.Path} })
			report := purge(blob)
			restore()
			require.NotNil(t, report)
			assert.False(t, report.Complete)
			// nothing deleted: the incremental bundle goes first, so the chain stays whole
			unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: full.ID})
			unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: inc.ID})
			_, err = repobundle.Export(ctx, repo)
			if !errors.Is(err, repobundle.ErrNotDue) {
				require.NoError(t, err, "the chain still works")
			}

			report = purge(blob)
			require.NotNil(t, report)
			assert.True(t, report.Complete)
			assert.Contains(t, stepOf(t, report, "export_chains").Items, "file "+stray+" (no bundle)")
			bundles, err := repo_model.FindRepoBundles(ctx, repo.ID)
			require.NoError(t, err)
			assert.Empty(t, bundles)
			assert.NoFileExists(t, filepath.Join(backups, stray))
			assert.NoFileExists(t, filepath.Join(backups, full.Path))
		})

		t.Run("off-cluster copies", func(t *testing.T) {
			_, blob := leak("offcluster")
			b, err := repobundle.Export(ctx, repo)
			require.NoError(t, err)
			require.NotEmpty(t, b.Path)
			gitInput(t, dir, "", "update-ref", "-d", "refs/heads/offcluster")
			until := timeutil.TimeStampNow().Add(3600)
			_, err = db.GetEngine(ctx).Exec("UPDATE repo_bundle SET off_cluster_unix = 1, off_cluster_until = ? WHERE id = ?", until, b.ID)
			require.NoError(t, err)
			localGone := func() bool {
				return unittest.AssertExistsAndLoadBean(t, &repo_model.RepoBundle{ID: b.ID}).LocalGone
			}

			// [backups_offcluster] is off: the copy can't be deleted, the local file can
			report := purge(blob)
			require.NotNil(t, report)
			assert.False(t, report.Complete)
			assert.Contains(t, stepOf(t, report, "export_chains").Note, "[backups_offcluster] is off")
			assert.Contains(t, stepOf(t, report, "export_chains").Items[0], "copied off-cluster")
			assert.NoFileExists(t, filepath.Join(backups, b.Path))
			assert.True(t, localGone(), "the row stays for the copy")

			// an immutability policy holds the copy: nothing is sent, the purge names the date
			requests := fakeImmutableOffCluster(t)
			report = purge(blob)
			require.NotNil(t, report)
			assert.False(t, report.Complete)
			assert.Contains(t, stepOf(t, report, "export_chains").Note, until.AsTime().UTC().Format(time.RFC3339))
			assert.Empty(t, requests())
			assert.True(t, localGone())

			// once it ended, the blob and each of its versions are deleted, then the row
			_, err = db.GetEngine(ctx).Exec("UPDATE repo_bundle SET off_cluster_until = ? WHERE id = ?", timeutil.TimeStampNow()-1, b.ID)
			require.NoError(t, err)
			report = purge(blob)
			require.NotNil(t, report)
			assert.True(t, report.Complete)
			assert.Equal(t, []string{"DELETE " + b.Path, "DELETE " + b.Path + " v1", "DELETE " + b.Path + " v2"}, requests())
			unittest.AssertNotExistsBean(t, &repo_model.RepoBundle{ID: b.ID})
		})
	})
}
