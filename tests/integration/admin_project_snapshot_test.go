// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	repo_service "forgejo.org/services/repository"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dirSnapshotter serves snapshots from copies under root/<id>, made by the test.
type dirSnapshotter struct{ root string }

func (d dirSnapshotter) CreateSnapshot(context.Context, string) (repostorage.Snapshot, error) {
	return repostorage.Snapshot{}, fmt.Errorf("not in this test")
}

func (d dirSnapshotter) ListSnapshots(context.Context, string) ([]repostorage.Snapshot, error) {
	return nil, nil
}
func (d dirSnapshotter) DeleteSnapshot(context.Context, string, string) error { return nil }
func (d dirSnapshotter) SnapshotPath(_, id string) string                     { return filepath.Join(d.root, id) }

func snapGit(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// snapCommit adds a commit to main of the bare repository at dir, without hooks.
func snapCommit(t *testing.T, dir, content string) string {
	t.Helper()
	blob := snapGit(t, dir, content, "hash-object", "-w", "--stdin")
	tree := snapGit(t, dir, "100644 blob "+blob+"\tfile.txt\n", "mktree")
	args := []string{"commit-tree", tree, "-m", content}
	if parent, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "-q", "refs/heads/main").Output(); err == nil {
		args = append(args, "-p", strings.TrimSpace(string(parent)))
	}
	c := snapGit(t, dir, "", args...)
	snapGit(t, dir, "", "update-ref", "refs/heads/main", c)
	return c
}

func TestAdminProjectSnapshots(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	root := t.TempDir()
	defer test.MockVariableValue(&repostorage.GetSnapshotter, func() repostorage.Snapshotter { return dirSnapshotter{root} })()

	ctx := asActor(t, 1, "user1")
	org := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
	admin := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1})
	group, err := repo_model.CreateRepoGroup(ctx, org, "snap-admin", "")
	require.NoError(t, err)
	repo, err := repo_service.CreateRepositoryDirectly(ctx, admin, org, repo_service.CreateRepoOptions{Name: "snapped", GroupID: group.ID, IsPrivate: true, DefaultBranch: "main"})
	require.NoError(t, err)
	at := snapCommit(t, repo.RepoPath(), "one")
	dst := filepath.Join(root, "s1", filepath.FromSlash(repo.StorageFolder))
	require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o755))
	out, err := exec.Command("cp", "-a", repo.RepoPath(), dst).CombinedOutput()
	require.NoError(t, err, "%s", out)
	s := &repo_model.ProjectSnapshot{
		GroupID: group.ID, OwnerID: org.ID, Share: repo.StorageShare, SnapshotID: "s1", CreatedUnix: timeutil.TimeStampNow(),
		Repos: []repo_model.ProjectSnapshotRepo{{ID: repo.ID, Name: repo.Name, Folder: repo.StorageFolder, ObjectFormat: repo.ObjectFormatName, DefaultBranch: "main"}},
	}
	require.NoError(t, repo_model.InsertProjectSnapshot(db.DefaultContext, s))
	later := snapCommit(t, repo.RepoPath(), "two")

	page := fmt.Sprintf("/admin/storage/snapshots/%d", group.ID)
	restoreURL := fmt.Sprintf("/api/v1/admin/projects/%d/snapshots/%d/restore", group.ID, s.ID)
	webRestore := func(dryRun string) *RequestWrapper {
		return NewRequestWithValues(t, "POST", page+"/restore", map[string]string{"snapshot_id": fmt.Sprint(s.ID), "dry_run": dryRun})
	}
	runs := func() int { return unittest.GetCount(t, &repo_model.ProjectRestoreRun{GroupID: group.ID}) }
	adminSession := loginUser(t, "user1")
	adminToken := getTokenForLoggedInUser(t, adminSession, auth_model.AccessTokenScopeWriteAdmin)

	t.Run("site admins only", func(t *testing.T) {
		session := loginUser(t, "user2")
		session.MakeRequest(t, NewRequest(t, "GET", page), http.StatusForbidden)
		session.MakeRequest(t, webRestore("false"), http.StatusForbidden)
		session.MakeRequest(t, NewRequest(t, "POST", page+"/take"), http.StatusForbidden)
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteAdmin)
		MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/admin/projects/%d/snapshots", group.ID)).AddTokenAuth(token), http.StatusForbidden)
		MakeRequest(t, NewRequestWithJSON(t, "POST", restoreURL, &api.RestoreProjectSnapshotOption{}).AddTokenAuth(token), http.StatusForbidden)
		MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/admin/projects/%d/restores", group.ID)).AddTokenAuth(token), http.StatusForbidden)
		assert.Zero(t, runs())
	})

	t.Run("a cross-origin post is refused", func(t *testing.T) {
		req := webRestore("false")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		adminSession.MakeRequest(t, req, http.StatusForbidden)
		assert.Zero(t, runs())
	})

	t.Run("refused in read-only maintenance", func(t *testing.T) {
		defer setMaintenance(t, setting.MaintenanceReadOnly, time.Time{})()
		req := webRestore("true")
		req.Header.Set("Referer", setting.AppURL+strings.TrimPrefix(page, "/"))
		adminSession.MakeRequest(t, req, http.StatusSeeOther)
		assertMaintenanceFlash(t, adminSession)
		MakeRequest(t, NewRequestWithJSON(t, "POST", restoreURL, &api.RestoreProjectSnapshotOption{}).AddTokenAuth(adminToken), http.StatusServiceUnavailable)
		MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("/api/v1/admin/projects/%d/snapshots", group.ID)).AddTokenAuth(adminToken), http.StatusServiceUnavailable)
		assert.Zero(t, runs())
	})

	waitRun := func(t *testing.T, id int64) *api.ProjectRestoreRun {
		t.Helper()
		var run api.ProjectRestoreRun
		require.Eventually(t, func() bool {
			req := NewRequest(t, "GET", fmt.Sprintf("/api/v1/admin/projects/%d/restores/%d", group.ID, id)).AddTokenAuth(adminToken)
			DecodeJSON(t, MakeRequest(t, req, http.StatusOK), &run)
			return run.Status != repo_model.ProjectRestoreRunning
		}, 30*time.Second, 50*time.Millisecond)
		require.Equal(t, repo_model.ProjectRestoreDone, run.Status, run.Error)
		return &run
	}

	var preview *api.ProjectRestoreRun
	t.Run("a dry run from the page changes nothing", func(t *testing.T) {
		adminSession.MakeRequest(t, webRestore("true"), http.StatusSeeOther)
		var list []*api.ProjectRestoreRun
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/admin/projects/%d/restores", group.ID)).AddTokenAuth(adminToken), http.StatusOK), &list)
		require.Len(t, list, 1)
		assert.True(t, list[0].DryRun)
		preview = waitRun(t, list[0].ID)
		require.NotNil(t, preview.Report)
		assert.True(t, preview.Report.DryRun)
		assert.Equal(t, later, snapGit(t, repo.RepoPath(), "", "rev-parse", "refs/heads/main"))

		resp := adminSession.MakeRequest(t, NewRequest(t, "GET", page), http.StatusOK)
		assert.Contains(t, resp.Body.String(), "project-snapshot-run-")
		assert.Contains(t, resp.Body.String(), "snapped (")
	})

	t.Run("one restore of a project at a time", func(t *testing.T) {
		_, release, err := globallock.Lock(context.Background(), fmt.Sprintf("project_restore_%d", group.ID))
		require.NoError(t, err)
		defer release()
		MakeRequest(t, NewRequestWithJSON(t, "POST", restoreURL, &api.RestoreProjectSnapshotOption{}).AddTokenAuth(adminToken), http.StatusConflict)
		adminSession.MakeRequest(t, webRestore("false"), http.StatusSeeOther)
		assert.Equal(t, 1, runs())
	})

	t.Run("the restore does what the dry run showed", func(t *testing.T) {
		var run api.ProjectRestoreRun
		DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", restoreURL, &api.RestoreProjectSnapshotOption{}).AddTokenAuth(adminToken), http.StatusAccepted), &run)
		done := waitRun(t, run.ID)
		require.NotNil(t, done.Report)
		assert.False(t, done.Report.DryRun)
		assert.Equal(t, preview.Report.Repos, done.Report.Repos)
		assert.Equal(t, "restored", done.Report.Repos[0].Result)
		assert.Equal(t, at, snapGit(t, repo.RepoPath(), "", "rev-parse", "refs/heads/main"))
	})

	t.Run("an unknown snapshot of the project is not found", func(t *testing.T) {
		MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/admin/projects/%d/snapshots/%d/restore", group.ID+1, s.ID), &api.RestoreProjectSnapshotOption{}).AddTokenAuth(adminToken), http.StatusNotFound)
		var list []*api.ProjectSnapshot
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/admin/projects/%d/snapshots", group.ID)).AddTokenAuth(adminToken), http.StatusOK), &list)
		require.Len(t, list, 1)
		assert.Equal(t, "s1", list[0].Snapshot)
	})
}
