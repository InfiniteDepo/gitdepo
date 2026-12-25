// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package azurestorage

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/json"
	"forgejo.org/services/projectsnapshot"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refOf returns the commit a ref of the repository at dir points to, "" if it has none.
func refOf(dir, ref string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--verify", "-q", ref).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// withoutNewIDs is a report's outcomes without the IDs only a real restore assigns.
func withoutNewIDs(r *projectsnapshot.Report) []projectsnapshot.Outcome {
	var out []projectsnapshot.Outcome
	for _, o := range r.Repos {
		c := *o
		if c.RepoID != 0 {
			c.NewRepoID = 0
		}
		out = append(out, c)
	}
	return out
}

func TestProjectSnapshotRestoreWikiAndPullRefs(t *testing.T) {
	_, group, org, admin := snapshotEnv(t)
	ctx := t.Context()
	api := newRepo(t, admin, org, group, "api")
	newRepo(t, admin, org, group, "web") // no wiki, no pull requests
	gitIn(t, t.TempDir(), "init", "--bare", "-b", "main", api.WikiPath())
	commit(t, api.WikiPath(), "main", "wiki one")
	wikiAt := refsOf(t, api.WikiPath())

	// pull requests 1 and 3 exist; 2 is gone but its ref is in the repository
	for _, index := range []int64{1, 3} {
		require.NoError(t, db.Insert(db.DefaultContext, &issues_model.Issue{RepoID: api.ID, Index: index, IsPull: true, PosterID: admin.ID, Title: "pr"}))
	}
	pr1At := commit(t, api.RepoPath(), "pr1", "pr one")
	pr2At := commit(t, api.RepoPath(), "pr2", "pr two")
	gitIn(t, api.RepoPath(), "update-ref", "refs/pull/1/head", pr1At)
	gitIn(t, api.RepoPath(), "update-ref", "refs/pull/2/head", pr2At)

	s, err := projectsnapshot.Take(ctx, group, "manual")
	require.NoError(t, err)

	// after the snapshot: the wiki moves on and gets a branch, the refs of 1 and 2 move, 3 gets one
	commit(t, api.WikiPath(), "main", "wiki two")
	commit(t, api.WikiPath(), "later", "wiki later")
	pr1Later := commit(t, api.RepoPath(), "pr1", "pr one later")
	gitIn(t, api.RepoPath(), "update-ref", "refs/pull/1/head", pr1Later)
	gitIn(t, api.RepoPath(), "update-ref", "refs/pull/2/head", pr1Later)
	gitIn(t, api.RepoPath(), "update-ref", "refs/pull/3/head", pr1Later)
	apiNow := refsOf(t, api.RepoPath())
	wikiNow := refsOf(t, api.WikiPath())

	t.Run("in place, the dry run matches the restore", func(t *testing.T) {
		preview, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID, DryRun: true})
		require.NoError(t, err)
		assert.True(t, preview.DryRun)
		assert.Equal(t, apiNow, refsOf(t, api.RepoPath()), "a dry run changes nothing")
		assert.Equal(t, wikiNow, refsOf(t, api.WikiPath()))
		assert.Equal(t, pr1Later, refOf(api.RepoPath(), "refs/pull/1/head"))

		report, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.NoError(t, err)
		assert.False(t, report.DryRun)
		assert.Equal(t, withoutNewIDs(report), withoutNewIDs(preview))
		assert.Equal(t, projectsnapshot.Outcome{RepoID: api.ID, Name: "api", Result: "restored", Wiki: true, PullRefs: 1}, *report.Repos[0])
		assert.False(t, report.Repos[1].Wiki)

		assert.Equal(t, wikiAt, refsOf(t, api.WikiPath()), "the wiki as in the snapshot, its later branch gone")
		assert.Equal(t, pr1At, refOf(api.RepoPath(), "refs/pull/1/head"), "the ref of an existing pull request comes back")
		assert.Equal(t, pr1At, refOf(api.RepoPath(), "refs/pull-requests/1/from"))
		assert.Equal(t, pr1Later, refOf(api.RepoPath(), "refs/pull/2/head"), "no pull request 2: its ref is left")
		assert.Equal(t, pr1Later, refOf(api.RepoPath(), "refs/pull/3/head"), "not in the snapshot: left")
	})

	t.Run("into a new project, the dry run matches the restore", func(t *testing.T) {
		preview, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID, NewProject: "wiki-copy", DryRun: true})
		require.NoError(t, err)
		_, err = repo_model.GetRepoGroupByName(db.DefaultContext, org.ID, "wiki-copy")
		require.ErrorIs(t, err, repo_model.ErrRepoGroupNotExist, "a dry run creates no project")

		report := restoreNew(t, s.ID, "wiki-copy")
		assert.Equal(t, withoutNewIDs(report), withoutNewIDs(preview))
		copied := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: report.Repos[0].NewRepoID})
		assert.Equal(t, wikiAt, refsOf(t, copied.WikiPath()))
		assert.True(t, copied.HasWiki())
		assert.Equal(t, pr1At, refOf(copied.RepoPath(), "refs/pull/1/head"), "pull requests of the live repository")
		assert.Empty(t, refOf(copied.RepoPath(), "refs/pull/2/head"))
		assert.Zero(t, unittest.GetCount(t, &issues_model.Issue{RepoID: copied.ID}), "no pull request rows")
	})

	t.Run("a purged repository's wiki is skipped with it", func(t *testing.T) {
		commit(t, api.WikiPath(), "main", "wiki after")
		wikiAfter := refsOf(t, api.WikiPath())
		require.NoError(t, repo_model.MarkProjectSnapshotPurged(db.DefaultContext, s.ID, api.ID))
		report, err := projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.NoError(t, err)
		assert.Equal(t, projectsnapshot.Outcome{RepoID: api.ID, Name: "api", Result: "skipped", Reason: "purged"}, *report.Repos[0])
		assert.Equal(t, wikiAfter, refsOf(t, api.WikiPath()))
	})
}

func TestProjectSnapshotRestoreRuns(t *testing.T) {
	_, group, org, admin := snapshotEnv(t)
	ctx := t.Context()
	newRepo(t, admin, org, group, "api")
	s, err := projectsnapshot.Take(ctx, group, "manual")
	require.NoError(t, err)

	t.Run("one restore of a project at a time", func(t *testing.T) {
		_, release, err := globallock.Lock(context.Background(), fmt.Sprintf("project_restore_%d", group.ID))
		require.NoError(t, err)
		defer release()
		_, err = projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.ErrorIs(t, err, projectsnapshot.ErrRestoreRunning)
		_, err = projectsnapshot.Restore(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID, DryRun: true})
		require.ErrorIs(t, err, projectsnapshot.ErrRestoreRunning)
		_, err = projectsnapshot.Start(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.ErrorIs(t, err, projectsnapshot.ErrRestoreRunning)
	})

	t.Run("a run in the background", func(t *testing.T) {
		stale := &repo_model.ProjectRestoreRun{GroupID: group.ID, SnapshotID: s.ID}
		require.NoError(t, repo_model.InsertProjectRestoreRun(db.DefaultContext, stale))
		run, err := projectsnapshot.Start(ctx, admin, projectsnapshot.RestoreOptions{SnapshotID: s.ID})
		require.NoError(t, err)
		stale = unittest.AssertExistsAndLoadBean(t, &repo_model.ProjectRestoreRun{ID: stale.ID})
		assert.Equal(t, repo_model.ProjectRestoreFailed, stale.Status, "left by a stopped instance")
		assert.Equal(t, "interrupted", stale.Error)

		require.Eventually(t, func() bool {
			r, err := repo_model.GetProjectRestoreRun(db.DefaultContext, group.ID, run.ID)
			return err == nil && r.Status != repo_model.ProjectRestoreRunning
		}, 30*time.Second, 20*time.Millisecond)
		run = unittest.AssertExistsAndLoadBean(t, &repo_model.ProjectRestoreRun{ID: run.ID})
		require.Equal(t, repo_model.ProjectRestoreDone, run.Status, run.Error)
		var report projectsnapshot.Report
		require.NoError(t, json.Unmarshal([]byte(run.Report), &report))
		assert.Equal(t, map[string]string{"api": "restored"}, outcomes(&report))
		assert.False(t, held(fmt.Sprintf("project_restore_%d", group.ID)), "the lock is released")
	})
}
