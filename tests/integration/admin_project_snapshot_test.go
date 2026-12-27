// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/services/forms"
	"forgejo.org/services/projectsnapshot"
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
		assert.False(t, list[0].WritesPaused)
	})

	t.Run("a snapshot with writes paused is shown as such", func(t *testing.T) {
		resp := adminSession.MakeRequest(t, NewRequest(t, "GET", page), http.StatusOK)
		assert.NotContains(t, resp.Body.String(), "writes paused")
		_, err := db.GetEngine(db.DefaultContext).ID(s.ID).Cols("writes_paused").Update(&repo_model.ProjectSnapshot{WritesPaused: true})
		require.NoError(t, err)
		var list []*api.ProjectSnapshot
		DecodeJSON(t, MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/api/v1/admin/projects/%d/snapshots", group.ID)).AddTokenAuth(adminToken), http.StatusOK), &list)
		require.Len(t, list, 1)
		assert.True(t, list[0].WritesPaused)
		resp = adminSession.MakeRequest(t, NewRequest(t, "GET", page), http.StatusOK)
		assert.Contains(t, resp.Body.String(), "writes paused")
	})
}

// An in-place restore that moves a pull request's head back makes its approvals stale, as a force push does: its pull
// ref follows the restored head and, with stale approvals dismissed, a merge needs a new approval.
func TestProjectSnapshotRestoreStalesApprovals(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		root := t.TempDir()
		defer test.MockVariableValue(&repostorage.GetSnapshotter, func() repostorage.Snapshotter { return dirSnapshotter{root} })()
		group := createProjectForKeys(t, 3, "snap-stale")
		moveRepoForKeys(t, 3, group.ID)
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
		base := fmt.Sprintf("/api/v1/repositories/%d", repo.ID)
		owner := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteRepository)
		reviewer := getUserToken(t, "user4", auth_model.AccessTokenScopeWriteRepository)
		MakeRequest(t, NewRequestWithJSON(t, "PUT", base+"/collaborators/user4", &api.AddCollaboratorOption{Permission: new("write")}).AddTokenAuth(owner), http.StatusNoContent)
		MakeRequest(t, NewRequestWithJSON(t, "POST", base+"/branch_protections", &api.CreateBranchProtectionOption{RuleName: "master", RequiredApprovals: 1, DismissStaleApprovals: true}).AddTokenAuth(owner), http.StatusCreated)
		change := func(branch, newBranch, path string) string {
			var fr api.FilesResponse
			DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", base+"/contents", &api.ChangeFilesOptions{
				FileOptions: api.FileOptions{BranchName: branch, NewBranchName: newBranch, Message: path}, Files: []*api.ChangeFileOperation{create(path, path)},
			}).AddTokenAuth(owner), http.StatusCreated), &fr)
			return fr.Commit.SHA
		}
		at := change("master", "feature", "one.txt")

		repo = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 3})
		dst := filepath.Join(root, "stale", filepath.FromSlash(repo.StorageFolder))
		require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o755))
		out, err := exec.Command("cp", "-a", repo.RepoPath(), dst).CombinedOutput()
		require.NoError(t, err, "%s", out)
		s := &repo_model.ProjectSnapshot{
			GroupID: group.ID, OwnerID: 3, Share: repo.StorageShare, SnapshotID: "stale", CreatedUnix: timeutil.TimeStampNow(),
			Repos: []repo_model.ProjectSnapshotRepo{{ID: repo.ID, Name: repo.Name, Folder: repo.StorageFolder, ObjectFormat: repo.ObjectFormatName, DefaultBranch: "master"}},
		}
		require.NoError(t, repo_model.InsertProjectSnapshot(db.DefaultContext, s))

		later := change("feature", "", "two.txt")
		var pr api.PullRequest
		DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", base+"/pulls", &api.CreatePullRequestOption{Head: "feature", Base: "master", Title: "feature"}).AddTokenAuth(owner), http.StatusCreated), &pr)
		approve := func() {
			MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("%s/pulls/%d/reviews", base, pr.Index), &api.CreatePullReviewOptions{Event: api.ReviewStateApproved}).AddTokenAuth(reviewer), http.StatusOK)
		}
		approve()
		// a branch made after the snapshot: the restore removes it, so its pull request is closed as after a delete push
		change("master", "gone", "three.txt")
		var gonePR api.PullRequest
		DecodeJSON(t, MakeRequest(t, NewRequestWithJSON(t, "POST", base+"/pulls", &api.CreatePullRequestOption{Head: "gone", Base: "master", Title: "gone"}).AddTokenAuth(owner), http.StatusCreated), &gonePR)
		settled := func(head string) {
			require.Eventually(t, func() bool {
				row := &issues_model.PullRequest{}
				has, err := db.GetEngine(db.DefaultContext).Where("base_repo_id = ? AND `index` = ?", repo.ID, pr.Index).Get(row)
				ref, _ := exec.Command("git", "-C", repo.RepoPath(), "rev-parse", fmt.Sprintf("refs/pull/%d/head", pr.Index)).Output()
				return err == nil && has && strings.TrimSpace(string(ref)) == head && row.Status != issues_model.PullRequestStatusChecking && !pullTaskRunning()
			}, 30*time.Second, 50*time.Millisecond)
		}
		settled(later)
		merge := func(expected int) {
			MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("%s/pulls/%d/merge", base, pr.Index), &forms.MergePullRequestForm{Do: "merge"}).AddTokenAuth(owner), expected)
		}

		report, err := projectsnapshot.Restore(asActor(t, 1, "user1"), unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 1}), projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.NoError(t, err)
		assert.Equal(t, "restored", report.Repos[0].Result)
		assert.Equal(t, at, snapGit(t, repo.RepoPath(), "", "rev-parse", "refs/heads/feature"))
		settled(at)
		assert.Empty(t, snapGit(t, repo.RepoPath(), "", "for-each-ref", "refs/heads/gone"), "pruned by the restore")
		require.Eventually(t, func() bool {
			issue := &issues_model.Issue{}
			has, err := db.GetEngine(db.DefaultContext).Where("repo_id = ? AND `index` = ?", repo.ID, gonePR.Index).Get(issue)
			return err == nil && has && issue.IsClosed
		}, 30*time.Second, 50*time.Millisecond, "the pull request of the pruned branch is closed")
		assert.False(t, unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: repo.ID, Index: pr.Index}).HasMerged)
		row := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: repo.ID, Index: pr.Index})
		review := unittest.AssertExistsAndLoadBean(t, &issues_model.Review{IssueID: row.IssueID, ReviewerID: 4, Type: issues_model.ReviewTypeApprove})
		assert.True(t, review.Stale, "the approval was given for a head that is gone")
		merge(http.StatusMethodNotAllowed)

		approve()
		merge(http.StatusOK)
	})
}
