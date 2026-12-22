// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package integration

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	issues_model "forgejo.org/models/issues"
	unit_model "forgejo.org/models/unit"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	pull_service "forgejo.org/services/pull"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The head ref of a new pull request is written outside the transaction that inserts it, so pull requests created at
// the same time in one repository don't wait for each other's git push, and a failed push leaves nothing behind (#583).
func TestPullCreateOutsideTransaction(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{Files: forgery.FilesInit{}})
		forgery.EnableRepoUnits(t, repo, unit_model.TypePullRequests)
		for _, branch := range []string{"held", "free", "failing"} {
			_, err := files_service.ChangeRepoFiles(git.DefaultContext, repo, user2, &files_service.ChangeRepoFilesOptions{
				Files: []*files_service.ChangeRepoFile{{
					Operation:     "create",
					TreePath:      branch + ".txt",
					ContentReader: strings.NewReader(branch),
				}},
				Message:   branch,
				OldBranch: "main",
				NewBranch: branch,
			})
			require.NoError(t, err)
		}

		// A reference-transaction hook in the repository holds or refuses the write of a refs/pull/ ref.
		dir := t.TempDir()
		hook := fmt.Sprintf(`#!/bin/sh
input=$(cat)
case "$input" in *refs/pull/*) ;; *) exit 0 ;; esac
[ "$1" = prepared ] || exit 0
case "$(echo "$input" | awk '{print $2}')" in *[1-9a-f]*) ;; *) exit 0 ;; esac
d=%q
[ -e "$d/fail" ] && exit 1
if [ -e "$d/hold" ] && mkdir "$d/holding" 2>/dev/null; then
	while [ ! -e "$d/release" ]; do sleep 0.05; done
fi
exit 0
`, dir)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "reference-transaction"), []byte(hook), 0o755))
		_, _, err := git.NewCommand(git.DefaultContext, "config", "--local", "core.hooksPath").AddDynamicArguments(dir).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
		require.NoError(t, err)

		newPull := func(branch string) (*issues_model.PullRequest, error) {
			issue := &issues_model.Issue{RepoID: repo.ID, Title: branch, PosterID: user2.ID, Poster: user2, IsPull: true}
			pr := &issues_model.PullRequest{
				HeadRepoID: repo.ID, BaseRepoID: repo.ID, HeadBranch: branch, BaseBranch: "main",
				HeadRepo: repo, BaseRepo: repo, Type: issues_model.PullRequestGitea,
			}
			return pr, pull_service.NewPullRequest(git.DefaultContext, repo, issue, nil, nil, pr, nil)
		}
		refExists := func(pr *issues_model.PullRequest) bool {
			_, _, err := git.NewCommand(git.DefaultContext, "show-ref", "--verify", "--quiet").AddDynamicArguments(pr.GetGitRefName()).RunStdString(&git.RunOpts{Dir: repo.RepoPath()})
			return err == nil
		}

		t.Run("Concurrent", func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "hold"), nil, 0o644))
			release := func() { _ = os.WriteFile(filepath.Join(dir, "release"), nil, 0o644) }
			defer release()

			type result struct {
				pr  *issues_model.PullRequest
				err error
			}
			heldDone := make(chan result, 1)
			go func() {
				pr, err := newPull("held")
				heldDone <- result{pr, err}
			}()
			assert.Eventually(t, func() bool {
				_, err := os.Stat(filepath.Join(dir, "holding"))
				return err == nil
			}, 30*time.Second, 50*time.Millisecond, "the first push never reached the hook")

			// the second pull request is created while the first one's push is held
			freeDone := make(chan result, 1)
			go func() {
				pr, err := newPull("free")
				freeDone <- result{pr, err}
			}()
			var free result
			select {
			case free = <-freeDone:
			case <-time.After(30 * time.Second):
				release()
				t.Fatal("the second pull request waited for the first one's git push")
			}
			require.NoError(t, free.err)
			select {
			case <-heldDone:
				t.Fatal("the first pull request finished while its push was held")
			default:
			}

			release()
			held := <-heldDone
			require.NoError(t, held.err)
			assert.Equal(t, held.pr.Index+1, free.pr.Index)
			for _, pr := range []*issues_model.PullRequest{held.pr, free.pr} {
				unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID, Index: pr.Index})
				assert.True(t, refExists(pr), pr.GetGitRefName())
			}
		})

		t.Run("FailedPush", func(t *testing.T) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "fail"), nil, 0o644))
			defer os.Remove(filepath.Join(dir, "fail"))

			pr, err := newPull("failing")
			require.Error(t, err)
			require.NotZero(t, pr.Index)
			unittest.AssertNotExistsBean(t, &issues_model.Issue{RepoID: repo.ID, Index: pr.Index})
			unittest.AssertNotExistsBean(t, &issues_model.PullRequest{BaseRepoID: repo.ID, HeadBranch: "failing"})
			assert.False(t, refExists(pr))
			assert.Equal(t, 2, unittest.GetCount(t, &issues_model.PullRequest{BaseRepoID: repo.ID}))

			// the next pull request gets the next number
			require.NoError(t, os.Remove(filepath.Join(dir, "fail")))
			pr2, err := newPull("failing")
			require.NoError(t, err)
			assert.Equal(t, pr.Index+1, pr2.Index)
			assert.True(t, refExists(pr2))
		})
	})
}
