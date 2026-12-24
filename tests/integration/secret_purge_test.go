// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	auth_model "forgejo.org/models/auth"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/private"
	api "forgejo.org/modules/structs"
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

func TestSecretPurge(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, _ *url.URL) {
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

		t.Run("purge", func(t *testing.T) {
			dryRunOff := false
			since := auditSinceID(t)
			text, extra := private.SecretPurge(ctx, private.SecretPurgeParams{Repo: repo.FullName(), Objects: objects})
			require.NoError(t, extra.Error)
			assert.Contains(t, text, `"dry_run":true`, "the command only reports without --run")

			report := purge(api.SecretPurgeOption{Objects: objects, DryRun: &dryRunOff}, http.StatusOK)
			assert.False(t, report.DryRun)
			assert.True(t, report.Complete)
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
			assert.NotEmpty(t, gitInput(t, dir, "", "rev-parse", "master"), "branches stay")
			entries := auditActions(t, since, "repo.objects.purged")
			require.Len(t, entries, 2)
			data := auditData(t, entries[1])
			assert.Equal(t, false, data["dry_run"])
			assert.Equal(t, true, data["complete"])
			assert.Contains(t, data["objects"], oldBlob)
		})
	})
}
