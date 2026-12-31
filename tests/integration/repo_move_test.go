// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	issues_model "forgejo.org/models/issues"
	"forgejo.org/models/perm"
	pull_model "forgejo.org/models/pull"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock/globallocktest"
	"forgejo.org/modules/migration"
	"forgejo.org/modules/private"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/services/automerge"
	"forgejo.org/services/forms"
	"forgejo.org/services/mergequeue"
	mirror_service "forgejo.org/services/mirror"
	"forgejo.org/services/repomove"
	repo_service "forgejo.org/services/repository"
	"forgejo.org/tests/forgery"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A repository moves to another share while users keep working: pushes, merges and auto merges that arrive during the
// switch wait for it and land at the new location; a move resumes after a stop at any step, can be cancelled before
// its switch and rolled back while its old copy is kept; a change that waits too long is refused with 503.
// readOnlyMove marks repo as in a read-only move, without running one, until the returned function or the end of the
// test ends it.
func readOnlyMove(t *testing.T, repo *repo_model.Repository) func() {
	t.Helper()
	// the move is a stand-in that never runs: a resume (at start or from the cron task) would otherwise queue it,
	// and its run fails at once and ends the read-only state while the test still expects it
	t.Cleanup(test.MockVariableValue(&repomove.Enqueue, func(context.Context, int64) error { return nil }))
	m := &repo_model.RepoMove{RepoID: repo.ID, Active: repo.ID, State: repo_model.RepoMoveQueued, ReadOnly: true}
	_, err := db.GetEngine(db.DefaultContext).Insert(m)
	require.NoError(t, err)
	end := func() {
		_, err := db.GetEngine(db.DefaultContext).ID(m.ID).Delete(new(repo_model.RepoMove))
		require.NoError(t, err)
	}
	t.Cleanup(end)
	return end
}

func TestRepoMove(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		// moves run where the test says, step by step
		defer test.MockVariableValue(&repomove.Enqueue, func(context.Context, int64) error { return nil })()
		defer test.MockVariableValue(&repomove.AfterStep, nil)()
		// runs after every test repository is deleted: their old copies go without waiting for the retention
		t.Cleanup(func() {
			require.NoError(t, repomove.Cleanup(db.DefaultContext))
			kept, err := os.ReadDir(filepath.Join(setting.RepoRootPath, ".repo-moves"))
			require.NoError(t, err)
			assert.Empty(t, kept)
		})
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		session := loginUser(t, "user2")
		token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository, auth_model.AccessTokenScopeWriteUser)
		apiURL := func(repo *repo_model.Repository, rest string) string {
			return fmt.Sprintf("/api/v1/repos/user2/%s/storage/moves%s", repo.Name, rest)
		}
		cloneURL := func(repo *repo_model.Repository) string {
			c := *u
			c.Path = "/user2/" + repo.Name + ".git"
			c.User = url.UserPassword("user2", token)
			return c.String()
		}
		newRepo := func(t *testing.T, name string) *repo_model.Repository {
			repo := forgery.CreateRepository(t, user2, &forgery.CreateRepositoryOptions{
				Name: name, Files: forgery.MapFS{"README.md": forgery.MapFile("# " + name)}, DefaultBranch: "main",
			})
			_, err := os.Stat(repo.RepoPath())
			require.NoError(t, err)
			return unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
		}
		start := func(t *testing.T, repo *repo_model.Repository, share string) *repo_model.RepoMove {
			t.Helper()
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", apiURL(repo, ""), &api.CreateRepoStorageMoveOption{TargetShare: share}).
				AddTokenAuth(token), http.StatusAccepted)
			var m api.RepoStorageMove
			DecodeJSON(t, resp, &m)
			assert.Equal(t, repo_model.RepoMoveQueued, m.State)
			return unittest.AssertExistsAndLoadBean(t, &repo_model.RepoMove{ID: m.ID})
		}
		moveOf := func(id int64) *repo_model.RepoMove {
			return unittest.AssertExistsAndLoadBean(t, &repo_model.RepoMove{ID: id})
		}
		gitIn := func(t *testing.T, dir string, args ...string) (string, error) {
			t.Helper()
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=user2", "GIT_AUTHOR_EMAIL=user2@example.com",
				"GIT_COMMITTER_NAME=user2", "GIT_COMMITTER_EMAIL=user2@example.com", "GIT_TERMINAL_PROMPT=0")
			out, err := cmd.CombinedOutput()
			return strings.TrimSpace(string(out)), err
		}
		mustGit := func(t *testing.T, dir string, args ...string) string {
			t.Helper()
			out, err := gitIn(t, dir, args...)
			require.NoError(t, err, out)
			return out
		}
		clone := func(t *testing.T, repo *repo_model.Repository) string {
			dir := t.TempDir()
			mustGit(t, dir, "clone", cloneURL(repo), ".")
			return dir
		}
		// commit adds a commit on top of the checkout's HEAD and pushes it to branch
		commit := func(t *testing.T, dir, branch, msg string) (string, error) {
			t.Helper()
			if out, err := gitIn(t, dir, "commit", "--allow-empty", "-m", msg); err != nil {
				return "", fmt.Errorf("%w: %s", err, out)
			}
			sha, err := gitIn(t, dir, "rev-parse", "HEAD")
			if err != nil {
				return "", err
			}
			if out, err := gitIn(t, dir, "push", "origin", "HEAD:refs/heads/"+branch); err != nil {
				return "", fmt.Errorf("%w: %s", err, out)
			}
			return sha, nil
		}
		// checkMoved checks that repo is at share now, complete and consistent with what was acknowledged
		checkMoved := func(t *testing.T, repo *repo_model.Repository, share string) *repo_model.Repository {
			t.Helper()
			repo = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
			assert.Equal(t, share, repo.StorageShare)
			if share != repostorage.LegacyShare {
				assert.Equal(t, fmt.Sprintf("%d.git", repo.ID), repo.StorageFolder)
			}
			mustGit(t, repo.RepoPath(), "fsck", "--connectivity-only", "--no-dangling")
			return repo
		}
		tip := func(t *testing.T, repo *repo_model.Repository, branch string) string {
			t.Helper()
			return mustGit(t, repo.RepoPath(), "rev-parse", "refs/heads/"+branch)
		}
		readOnly := func(t *testing.T, dir string) {
			t.Helper()
			require.NoError(t, filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
				if err != nil || !d.IsDir() {
					return err
				}
				return os.Chmod(p, 0o555)
			}))
		}
		stopAt := func(step string, f func(m *repo_model.RepoMove) error) func() {
			return test.MockVariableValue(&repomove.AfterStep, func(m *repo_model.RepoMove, s string) error {
				if s == step {
					return f(m)
				}
				return nil
			})
		}

		t.Run("concurrent pushes", func(t *testing.T) {
			since := auditMaxID(t)
			repo := newRepo(t, "move-push")
			source := repo.RepoPath()
			const pushers = 3
			dirs := make([]string, pushers)
			for i := range dirs {
				dirs[i] = clone(t, repo)
			}

			var mu sync.Mutex
			acked := make([][]string, pushers)
			var pushErrs []error
			stop := make(chan struct{})
			var wg sync.WaitGroup
			for i := range pushers {
				wg.Go(func() {
					for n := 0; ; n++ {
						select {
						case <-stop:
							return
						default:
						}
						sha, err := commit(t, dirs[i], fmt.Sprintf("b%d", i), fmt.Sprintf("push %d of %d", n, i))
						mu.Lock()
						if err != nil {
							pushErrs = append(pushErrs, err)
						} else {
							acked[i] = append(acked[i], sha)
						}
						mu.Unlock()
						if err != nil {
							return
						}
					}
				})
			}
			pushed := func(n int) func() bool {
				return func() bool {
					mu.Lock()
					defer mu.Unlock()
					for _, a := range acked {
						if len(a) < n {
							return false
						}
					}
					return true
				}
			}
			require.Eventually(t, pushed(1), 30*time.Second, 50*time.Millisecond)

			// the switch holds the write lock a while: pushes wait for it, none reaches the source meanwhile
			defer stopAt(repomove.StepReadOnly, func(m *repo_model.RepoMove) error {
				before := mustGit(t, m.SourcePath(), "for-each-ref")
				time.Sleep(time.Second)
				assert.Equal(t, before, mustGit(t, m.SourcePath(), "for-each-ref"), "a push reached the source during the switch")
				return nil
			})()
			m := start(t, repo, "u-2")
			require.NoError(t, repomove.Run(t.Context(), m.ID))
			n := 0
			mu.Lock()
			for _, a := range acked {
				n = max(n, len(a))
			}
			mu.Unlock()
			require.Eventually(t, pushed(n+2), 30*time.Second, 50*time.Millisecond, "pushes after the switch")
			close(stop)
			wg.Wait()
			require.Empty(t, pushErrs)

			m = moveOf(m.ID)
			assert.Equal(t, repo_model.RepoMoveDone, m.State)
			assert.Positive(t, m.Rounds)
			assert.NotZero(t, m.RetainUntil)
			repo = checkMoved(t, repo, "u-2")
			for i, shas := range acked {
				assert.Equal(t, shas[len(shas)-1], tip(t, repo, fmt.Sprintf("b%d", i)), "the last acknowledged push")
				for _, sha := range shas {
					mustGit(t, repo.RepoPath(), "cat-file", "-e", sha+"^{commit}")
				}
			}
			assert.DirExists(t, filepath.Join(setting.RepoRootPath, ".repo-moves", fmt.Sprintf("%d.git", m.ID)), "the old copy is kept")
			assert.NoDirExists(t, source)

			for _, action := range []string{"repo.storage.move_started", "repo.storage.cutover", "repo.storage.move_finished"} {
				e := repoOne(t, since, action, repo)
				assert.Contains(t, e.Data, `"to_share":"u-2"`)
			}

			// the status endpoint
			resp := MakeRequest(t, NewRequest(t, "GET", apiURL(repo, fmt.Sprintf("/%d", m.ID))).AddTokenAuth(token), http.StatusOK)
			var got api.RepoStorageMove
			DecodeJSON(t, resp, &got)
			assert.Equal(t, repo_model.RepoMoveDone, got.State)
			assert.Equal(t, "u-2", got.TargetShare)
			require.NotNil(t, got.RetainUntil)
			resp = MakeRequest(t, NewRequest(t, "GET", apiURL(repo, "")).AddTokenAuth(token), http.StatusOK)
			var list []api.RepoStorageMove
			DecodeJSON(t, resp, &list)
			require.Len(t, list, 1)

			// a second move to where it is is refused
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiURL(repo, ""), &api.CreateRepoStorageMoveOption{TargetShare: "u-2"}).
				AddTokenAuth(token), http.StatusConflict)
		})

		t.Run("crash and resume", func(t *testing.T) {
			for i, step := range []string{repomove.StepTarget, repomove.StepFetched, repomove.StepReadOnly, repomove.StepFinalFetch, repomove.StepVerified, repomove.StepKept, repomove.StepSwitched} {
				t.Run(step, func(t *testing.T) {
					repo := newRepo(t, fmt.Sprintf("move-crash-%d", i))
					source := repo.RepoPath()
					dir := clone(t, repo)
					m := start(t, repo, "u-2")
					func() {
						defer stopAt(step, func(*repo_model.RepoMove) error { return errors.New("crash") })()
						require.Error(t, repomove.Run(t.Context(), m.ID))
					}()
					m = moveOf(m.ID)
					var sha string
					switch step {
					case repomove.StepTarget, repomove.StepFetched, repomove.StepSwitched:
						if step == repomove.StepSwitched {
							assert.Equal(t, repo_model.RepoMoveDone, m.State)
						} else {
							assert.Equal(t, repo_model.RepoMoveCopying, m.State)
						}
						// a push between the crash and the resume is not lost
						var err error
						sha, err = commit(t, dir, "main", "between")
						require.NoError(t, err)
					case repomove.StepKept:
						assert.Equal(t, repo_model.RepoMoveCutover, m.State)
						assert.NoDirExists(t, source, "the legacy source is set aside before the switch")
					default:
						assert.Equal(t, repo_model.RepoMoveCutover, m.State)
						// a process that dies in its cutover leaves the source read-only
						readOnly(t, source)
					}

					// the resumed move puts the source back and lets it take writes before it tries the cutover again
					func() {
						defer stopAt(repomove.StepResumed, func(*repo_model.RepoMove) error {
							var err error
							sha, err = commit(t, dir, "main", "resumed")
							require.NoError(t, err)
							return nil
						})()
						require.NoError(t, repomove.Run(t.Context(), m.ID))
					}()
					assert.Equal(t, repo_model.RepoMoveDone, moveOf(m.ID).State)
					repo = checkMoved(t, repo, "u-2")
					assert.Equal(t, sha, tip(t, repo, "main"))
					assert.NoDirExists(t, source)
				})
			}
		})

		var rollbackRepo *repo_model.Repository
		outer := t
		t.Run("cancel", func(t *testing.T) {
			since := auditMaxID(t)
			repo := newRepo(outer, "move-cancel") // the rollback below continues with it
			source := repo.RepoPath()
			head := tip(t, repo, "main")
			var target string
			func() {
				defer stopAt(repomove.StepFetched, func(m *repo_model.RepoMove) error {
					target = m.TargetPath()
					assert.DirExists(t, target)
					MakeRequest(t, NewRequest(t, "POST", apiURL(repo, fmt.Sprintf("/%d/cancel", m.ID))).AddTokenAuth(token), http.StatusAccepted)
					return nil
				})()
				m := start(t, repo, "u-2")
				require.NoError(t, repomove.Run(t.Context(), m.ID))
				assert.Equal(t, repo_model.RepoMoveCancelled, moveOf(m.ID).State)
			}()
			assert.NoDirExists(t, target, "the partial copy is removed")
			repo = checkMoved(t, repo, repostorage.LegacyShare)
			assert.Equal(t, source, repo.RepoPath())
			assert.Equal(t, head, tip(t, repo, "main"))
			repoOne(t, since, "repo.storage.move_cancelled", repo)

			// a move in its cutover can't be cancelled
			func() {
				defer stopAt(repomove.StepReadOnly, func(m *repo_model.RepoMove) error {
					MakeRequest(t, NewRequest(t, "POST", apiURL(repo, fmt.Sprintf("/%d/cancel", m.ID))).AddTokenAuth(token), http.StatusConflict)
					return nil
				})()
				m := start(t, repo, "u-2")
				require.NoError(t, repomove.Run(t.Context(), m.ID))
				assert.Equal(t, repo_model.RepoMoveDone, moveOf(m.ID).State)
			}()
			rollbackRepo = checkMoved(t, repo, "u-2")
		})

		t.Run("rollback", func(t *testing.T) {
			require.NotNil(t, rollbackRepo)
			repo := rollbackRepo
			moves, err := repo_model.FindRepoMoves(t.Context(), repo.ID)
			require.NoError(t, err)
			done := moves[0]
			require.Equal(t, repo_model.RepoMoveDone, done.State)

			// changes after the move are carried back
			dir := clone(t, repo)
			sha, err := commit(t, dir, "main", "after the move")
			require.NoError(t, err)

			resp := MakeRequest(t, NewRequest(t, "POST", apiURL(repo, fmt.Sprintf("/%d/rollback", done.ID))).AddTokenAuth(token), http.StatusAccepted)
			var rb api.RepoStorageMove
			DecodeJSON(t, resp, &rb)
			assert.Equal(t, done.ID, rb.RollbackOf)
			require.NoError(t, repomove.Run(t.Context(), rb.ID))
			assert.Equal(t, repo_model.RepoMoveDone, moveOf(rb.ID).State)
			assert.Equal(t, repo_model.RepoMoveRolledBack, moveOf(done.ID).State)
			repo = checkMoved(t, repo, repostorage.LegacyShare)
			assert.Equal(t, done.SourceFolder, repo.StorageFolder)
			assert.Equal(t, sha, tip(t, repo, "main"))
			sha, err = commit(t, dir, "main", "after the rollback")
			require.NoError(t, err)
			assert.Equal(t, sha, tip(t, repo, "main"))

			// a rolled back move can't be rolled back again
			MakeRequest(t, NewRequest(t, "POST", apiURL(repo, fmt.Sprintf("/%d/rollback", done.ID))).AddTokenAuth(token), http.StatusConflict)

			// once the retention ends, the cron task removes the old copy (here the by-id one), never the current one
			kept := moveOf(rb.ID)
			_, err = db.GetEngine(t.Context()).Exec("UPDATE repo_move SET retain_until = 1 WHERE id = ?", kept.ID)
			require.NoError(t, err)
			assert.DirExists(t, kept.SourcePath())
			require.NoError(t, repomove.Cleanup(t.Context()))
			assert.NoDirExists(t, kept.SourcePath())
			assert.Zero(t, moveOf(kept.ID).RetainUntil)
			assert.DirExists(t, repo.RepoPath())
			MakeRequest(t, NewRequest(t, "POST", apiURL(repo, fmt.Sprintf("/%d/rollback", kept.ID))).AddTokenAuth(token), http.StatusConflict)
		})

		t.Run("merges during the switch", func(t *testing.T) {
			repo := newRepo(t, "move-merge")
			dir := clone(t, repo)
			apiCtx := NewAPITestContext(t, "user2", repo.Name, auth_model.AccessTokenScopeWriteRepository)
			pulls := make([]*issues_model.PullRequest, 3)
			for i := range pulls {
				mustGit(t, dir, "checkout", "-q", "-b", fmt.Sprintf("f%d", i), "origin/main")
				require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.txt", i)), []byte("change"), 0o644))
				mustGit(t, dir, "add", ".")
				_, err := commit(t, dir, fmt.Sprintf("f%d", i), fmt.Sprintf("feature %d", i))
				require.NoError(t, err)
				pr, err := doAPICreatePullRequest(apiCtx, "user2", repo.Name, "main", fmt.Sprintf("f%d", i))(t)
				require.NoError(t, err)
				pulls[i] = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
			}
			require.Eventually(t, func() bool {
				for _, pr := range pulls {
					if unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID}).Status != issues_model.PullRequestStatusMergeable {
						return false
					}
				}
				return true
			}, 30*time.Second, 50*time.Millisecond)
			require.NoError(t, pull_model.ScheduleAutoMerge(db.DefaultContext, user2, pulls[2].ID, repo_model.MergeStyleMerge, "auto merge", false, 0, 0, "", false))

			var wg sync.WaitGroup
			results := make([]*httptest.ResponseRecorder, 2)
			defer stopAt(repomove.StepReadOnly, func(*repo_model.RepoMove) error {
				wg.Go(func() {
					results[0] = session.MakeRequest(t, NewRequestWithValues(t, "POST", fmt.Sprintf("/user2/%s/pulls/%d/merge", repo.Name, pulls[0].Index),
						map[string]string{"do": string(repo_model.MergeStyleMerge)}), NoExpectedStatus)
				})
				wg.Go(func() {
					results[1] = MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/user2/%s/pulls/%d/merge", repo.Name, pulls[1].Index),
						&forms.MergePullRequestForm{Do: string(repo_model.MergeStyleMerge)}).AddTokenAuth(token), NoExpectedStatus)
				})
				wg.Go(func() {
					automerge.StartPRCheckAndAutoMerge(audit_model.WithSystem(db.DefaultContext, "test"), pulls[2])
				})
				time.Sleep(time.Second)
				for _, pr := range pulls {
					assert.False(t, unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID}).HasMerged, "merged during the switch")
				}
				return nil
			})()
			m := start(t, repo, "u-2")
			require.NoError(t, repomove.Run(t.Context(), m.ID))
			wg.Wait()
			assert.Equal(t, http.StatusOK, results[0].Code, results[0].Body.String())
			assert.Equal(t, http.StatusOK, results[1].Code, results[1].Body.String())

			repo = checkMoved(t, repo, "u-2")
			main := tip(t, repo, "main")
			for _, pr := range pulls {
				pr = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
				require.True(t, pr.HasMerged, "pull request %d", pr.Index)
				mustGit(t, repo.RepoPath(), "merge-base", "--is-ancestor", pr.MergedCommitID, main)
			}
			unittest.AssertNotExistsBean(t, &pull_model.AutoMerge{PullID: pulls[2].ID})
		})

		t.Run("timeout", func(t *testing.T) {
			defer test.MockVariableValue(&setting.RepoStorage.MoveLockTimeout, time.Second)()
			repo := newRepo(t, "move-timeout")
			dir := clone(t, repo)
			defer stopAt(repomove.StepReadOnly, func(*repo_model.RepoMove) error {
				// git over HTTP shows the message
				_, err := gitIn(t, dir, "commit", "--allow-empty", "-m", "refused")
				require.NoError(t, err)
				out, err := gitIn(t, dir, "push", "origin", "HEAD:refs/heads/main")
				require.Error(t, err)
				assert.Contains(t, out, repo_model.SwitchingStorageMessage)

				// the API answers 503 with Retry-After
				resp := MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/user2/%s/branches", repo.Name),
					&api.CreateBranchRepoOption{BranchName: "refused", OldRefName: "main"}).AddTokenAuth(token), http.StatusServiceUnavailable)
				assert.Equal(t, "10", resp.Header().Get("Retry-After"))
				assert.Contains(t, resp.Body.String(), repo_model.SwitchingStorageMessage)

				// a web edit gets the 503 page
				resp = session.MakeRequest(t, NewRequestWithValues(t, "POST", fmt.Sprintf("/user2/%s/_new/main/", repo.Name), map[string]string{
					"tree_path": "new.txt", "content": "refused", "commit_choice": "direct", "commit_mail_id": "-1", "last_commit": tip(t, repo, "main"),
				}), http.StatusServiceUnavailable)
				assert.Equal(t, "10", resp.Header().Get("Retry-After"))
				assert.Contains(t, resp.Body.String(), repo_model.SwitchingStorageMessage)

				// serv (pushes over SSH) gets the same text for git
				_, _, _, extra := private.ServWriteLock(t.Context(), repo.ID)
				assert.Equal(t, http.StatusServiceUnavailable, extra.StatusCode)
				assert.Equal(t, repo_model.SwitchingStorageMessage, extra.UserMsg)
				return nil
			})()
			m := start(t, repo, "u-2")
			require.NoError(t, repomove.Run(t.Context(), m.ID))
			repo = checkMoved(t, repo, "u-2")
			_, err := gitIn(t, dir, "push", "origin", "HEAD:refs/heads/main")
			require.NoError(t, err)
			head, err := gitIn(t, dir, "rev-parse", "HEAD")
			require.NoError(t, err)
			assert.Equal(t, head, tip(t, repo, "main"))
			// the refused changes left nothing behind
			_, err = gitIn(t, repo.RepoPath(), "rev-parse", "--verify", "refs/heads/refused")
			require.Error(t, err)

			// serv gets the location once it may push
			loc, _, release, extra := private.ServWriteLock(t.Context(), repo.ID)
			require.NoError(t, extra.Error)
			assert.Equal(t, "u-2", loc.StorageShare)
			release()
		})

		t.Run("failed verification", func(t *testing.T) {
			since := auditMaxID(t)
			repo := newRepo(t, "move-fail")
			source := repo.RepoPath()
			head := tip(t, repo, "main")
			var target string
			func() {
				// a ref only the target has: the ref lists differ
				defer stopAt(repomove.StepFinalFetch, func(m *repo_model.RepoMove) error {
					target = m.TargetPath()
					mustGit(t, target, "update-ref", "refs/heads/extra", head)
					return nil
				})()
				m := start(t, repo, "u-2")
				require.NoError(t, repomove.Run(t.Context(), m.ID))
				failed := moveOf(m.ID)
				assert.Equal(t, repo_model.RepoMoveFailed, failed.State)
				assert.NotEmpty(t, failed.Error)
			}()
			assert.NoDirExists(t, target, "the target is removed")
			repo = checkMoved(t, repo, repostorage.LegacyShare)
			assert.Equal(t, source, repo.RepoPath())
			repoOne(t, since, "repo.storage.move_failed", repo)
			// the source takes writes again
			_, err := commit(t, clone(t, repo), "main", "after the failure")
			require.NoError(t, err)
		})

		t.Run("stale save", func(t *testing.T) {
			repo := newRepo(t, "move-stale")
			stale := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
			m := start(t, repo, "u-2")
			require.NoError(t, repomove.Run(t.Context(), m.ID))
			repo = checkMoved(t, repo, "u-2")
			sha, err := commit(t, clone(t, repo), "main", "after the move")
			require.NoError(t, err)

			// a settings save with the repository as it was loaded before the switch
			stale.Description = "saved late"
			require.NoError(t, repo_module.UpdateRepository(db.DefaultContext, stale, false))
			repo = checkMoved(t, repo, "u-2")
			assert.Equal(t, "saved late", repo.Description)
			assert.Equal(t, sha, tip(t, repo, "main"))
		})

		t.Run("push mirror remote after the switch", func(t *testing.T) {
			repo := newRepo(t, "move-mirror")
			stale := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
			m := start(t, repo, "u-2")
			require.NoError(t, repomove.Run(t.Context(), m.ID))
			repo = checkMoved(t, repo, "u-2")

			pm := &repo_model.PushMirror{RepoID: repo.ID, Repo: stale, RemoteName: "remote_mirror_moved"}
			require.NoError(t, mirror_service.AddPushMirrorRemote(db.DefaultContext, pm, "https://example.com/mirror.git"))
			assert.Equal(t, "https://example.com/mirror.git", mustGit(t, repo.RepoPath(), "config", "remote.remote_mirror_moved.url"))
			pm.Repo = unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: repo.ID})
			pm.Repo.StorageShare, pm.Repo.StorageFolder = stale.StorageShare, stale.StorageFolder
			require.NoError(t, mirror_service.RemovePushMirrorRemote(db.DefaultContext, pm))
			_, err := gitIn(t, repo.RepoPath(), "config", "remote.remote_mirror_moved.url")
			require.Error(t, err)
		})

		t.Run("lost lock", func(t *testing.T) {
			repo := newRepo(t, "move-lost")
			dir := clone(t, repo)
			head := tip(t, repo, "main")
			globallocktest.LoseLocks(t)

			// git over HTTP runs with the hold: a lost lock stops the push
			_, err := commit(t, dir, "main", "lost")
			require.Error(t, err)
			assert.Equal(t, head, tip(t, repo, "main"))

			// serv learns that the hold ended, and stops git
			loc, lost, release, extra := private.ServWriteLock(t.Context(), repo.ID)
			require.NoError(t, extra.Error)
			defer release()
			assert.Equal(t, repo.StorageShare, loc.StorageShare)
			select {
			case <-lost:
			case <-time.After(10 * time.Second):
				t.Fatal("the end of the hold was not reported")
			}
		})

		t.Run("cleanup and rollback", func(t *testing.T) {
			repo := newRepo(t, "move-race")
			m := start(t, repo, "u-2")
			require.NoError(t, repomove.Run(t.Context(), m.ID))
			repo = checkMoved(t, repo, "u-2")
			done := moveOf(m.ID)
			expire := func(id, until int64) {
				_, err := db.GetEngine(t.Context()).Exec("UPDATE repo_move SET retain_until = ? WHERE id = ?", until, id)
				require.NoError(t, err)
			}

			// the retention ends while a rollback runs: the cleanup leaves the copy to it
			resp := MakeRequest(t, NewRequest(t, "POST", apiURL(repo, fmt.Sprintf("/%d/rollback", done.ID))).AddTokenAuth(token), http.StatusAccepted)
			var rb api.RepoStorageMove
			DecodeJSON(t, resp, &rb)
			expire(done.ID, 1)
			require.NoError(t, repomove.Cleanup(t.Context()))
			assert.DirExists(t, filepath.Join(setting.RepoRootPath, ".repo-moves", fmt.Sprintf("%d.git", done.ID)))
			assert.EqualValues(t, 1, moveOf(done.ID).RetainUntil)

			// the cleanup released the copy after it looked for rollbacks: the rollback is refused at its switch
			expire(done.ID, 0)
			require.NoError(t, repomove.Run(t.Context(), rb.ID))
			assert.Equal(t, repo_model.RepoMoveFailed, moveOf(rb.ID).State)
			assert.Equal(t, repo_model.RepoMoveDone, moveOf(done.ID).State)
			checkMoved(t, repo, "u-2")
			assert.NoDirExists(t, filepath.Join(setting.RepoRootPath, ".repo-moves", fmt.Sprintf("%d.git", done.ID)), "nothing keeps it")
			assert.NoDirExists(t, done.SourcePath())
		})

		t.Run("read only", func(t *testing.T) {
			since := auditMaxID(t)
			repo := newRepo(t, "move-ro")
			dir := clone(t, repo)
			apiCtx := NewAPITestContext(t, "user2", repo.Name, auth_model.AccessTokenScopeWriteRepository)
			pulls := make([]*issues_model.PullRequest, 3)
			for i := range pulls {
				mustGit(t, dir, "checkout", "-q", "-b", fmt.Sprintf("ro%d", i), "origin/main")
				require.NoError(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("ro%d.txt", i)), []byte("change"), 0o644))
				mustGit(t, dir, "add", ".")
				_, err := commit(t, dir, fmt.Sprintf("ro%d", i), fmt.Sprintf("feature %d", i))
				require.NoError(t, err)
				pr, err := doAPICreatePullRequest(apiCtx, "user2", repo.Name, "main", fmt.Sprintf("ro%d", i))(t)
				require.NoError(t, err)
				pulls[i] = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
			}
			require.Eventually(t, func() bool {
				for _, pr := range pulls {
					if unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID}).Status != issues_model.PullRequestStatusMergeable {
						return false
					}
				}
				return true
			}, 30*time.Second, 50*time.Millisecond)
			mustGit(t, dir, "checkout", "-q", "main")
			mustGit(t, dir, "pull", "-q", "origin", "main")
			// an auto merge, and a merge queue entry (which the queue drops once it runs: no rule asks for a queue)
			require.NoError(t, pull_model.ScheduleAutoMerge(db.DefaultContext, user2, pulls[1].ID, repo_model.MergeStyleMerge, "auto merge", false, 0, 0, "", false))
			require.NoError(t, pull_model.AddToMergeQueue(db.DefaultContext, &pull_model.MergeQueueEntry{
				RepoID: repo.ID, BaseBranch: "main", PullID: pulls[2].ID, MergeStyle: repo_model.MergeStyleMerge,
				HeadCommitID: pulls[2].HeadCommitID, EnqueuedByID: user2.ID,
			}))

			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", apiURL(repo, ""), &api.CreateRepoStorageMoveOption{TargetShare: "u-2", ReadOnly: true}).
				AddTokenAuth(token), http.StatusAccepted)
			var started api.RepoStorageMove
			DecodeJSON(t, resp, &started)
			assert.True(t, started.ReadOnly)

			checked := false
			defer stopAt(repomove.StepFetched, func(*repo_model.RepoMove) error {
				if checked {
					return nil
				}
				checked = true
				// a push gets the message in git's output
				_, err := gitIn(t, dir, "commit", "--allow-empty", "-m", "refused")
				require.NoError(t, err)
				out, err := gitIn(t, dir, "push", "origin", "HEAD:refs/heads/main")
				require.Error(t, err)
				assert.Contains(t, out, repo_model.ReadOnlyMoveMessage)
				_, _, _, extra := private.ServWriteLock(t.Context(), repo.ID)
				assert.Equal(t, http.StatusServiceUnavailable, extra.StatusCode)
				assert.Equal(t, repo_model.ReadOnlyMoveMessage, extra.UserMsg)

				// the API and the web answer 503, without waiting for a lock timeout
				resp := MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/user2/%s/branches", repo.Name),
					&api.CreateBranchRepoOption{BranchName: "refused", OldRefName: "main"}).AddTokenAuth(token), http.StatusServiceUnavailable)
				assert.Equal(t, "60", resp.Header().Get("Retry-After"))
				assert.Contains(t, resp.Body.String(), repo_model.ReadOnlyMoveMessage)
				resp = session.MakeRequest(t, NewRequestWithValues(t, "POST", fmt.Sprintf("/user2/%s/_new/main/", repo.Name), map[string]string{
					"tree_path": "new.txt", "content": "refused", "commit_choice": "direct", "commit_mail_id": "-1", "last_commit": tip(t, repo, "main"),
				}), http.StatusServiceUnavailable)
				assert.Contains(t, resp.Body.String(), repo_model.ReadOnlyMoveMessage)
				MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/user2/%s/pulls/%d/merge", repo.Name, pulls[0].Index),
					&forms.MergePullRequestForm{Do: string(repo_model.MergeStyleMerge)}).AddTokenAuth(token), http.StatusServiceUnavailable)

				// the pages say why and hide what would be refused
				htmlDoc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/user2/"+repo.Name), http.StatusOK).Body)
				htmlDoc.AssertElement(t, "#read-only-move-banner", true)
				htmlDoc = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/user2/%s/pulls/%d", repo.Name, pulls[0].Index)), http.StatusOK).Body)
				htmlDoc.AssertElement(t, "#personal-repo-merge-locked", true)

				// comments still work
				session.MakeRequest(t, NewRequestWithValues(t, "POST", fmt.Sprintf("/user2/%s/issues/%d/comments", repo.Name, pulls[0].Index),
					map[string]string{"content": "still works"}), http.StatusOK)
				unittest.AssertExistsAndLoadBean(t, &issues_model.Comment{IssueID: pulls[0].IssueID, Content: "still works"})

				// the auto merge and the merge queue wait for the move
				automerge.StartPRCheckAndAutoMerge(audit_model.WithSystem(db.DefaultContext, "test"), pulls[1])
				_, err = mergequeue.TryProcess(db.DefaultContext, repo.ID, "main")
				require.NoError(t, err)
				for _, pr := range pulls {
					assert.False(t, unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID}).HasMerged)
				}
				unittest.AssertExistsAndLoadBean(t, &pull_model.AutoMerge{PullID: pulls[1].ID})
				unittest.AssertExistsAndLoadBean(t, &pull_model.MergeQueueEntry{PullID: pulls[2].ID})
				return nil
			})()
			require.NoError(t, repomove.Run(t.Context(), started.ID))
			require.True(t, checked)
			m := moveOf(started.ID)
			assert.Equal(t, repo_model.RepoMoveDone, m.State)
			assert.LessOrEqual(t, m.Rounds, 2, "nothing changes while it is copied")
			repo = checkMoved(t, repo, "u-2")
			_, err := gitIn(t, repo.RepoPath(), "rev-parse", "--verify", "refs/heads/refused")
			require.Error(t, err, "the refused changes left nothing behind")
			assert.False(t, unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pulls[0].ID}).HasMerged)

			// the move woke the auto merge and the merge queue
			assert.True(t, unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pulls[1].ID}).HasMerged)
			unittest.AssertNotExistsBean(t, &pull_model.AutoMerge{PullID: pulls[1].ID})
			unittest.AssertNotExistsBean(t, &pull_model.MergeQueueEntry{PullID: pulls[2].ID})

			// writable again, and the page says nothing more
			mustGit(t, dir, "pull", "-q", "--no-rebase", "origin", "main")
			_, err = commit(t, dir, "main", "after the move")
			require.NoError(t, err)
			htmlDoc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/user2/"+repo.Name), http.StatusOK).Body)
			htmlDoc.AssertElement(t, "#read-only-move-banner", false)
			assert.Contains(t, repoOne(t, since, "repo.storage.move_started", repo).Data, `"read_only":true`)
		})

		t.Run("progress page", func(t *testing.T) {
			repo := newRepo(t, "move-page")
			page := fmt.Sprintf("/user2/%s/settings/storage", repo.Name)
			htmlDoc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", page), http.StatusOK).Body)
			htmlDoc.AssertElement(t, `#target_share option[value="u-2"]`, true)
			htmlDoc.AssertElement(t, "#storage-moves[hx-get]", false)

			// start a move from the page: it shows on every page of the repository, and the admin list has it
			session.MakeRequest(t, NewRequestWithValues(t, "POST", page, map[string]string{"target_share": "u-2"}), http.StatusSeeOther)
			moves, err := repo_model.FindRepoMoves(db.DefaultContext, repo.ID)
			require.NoError(t, err)
			require.Len(t, moves, 1)
			m := moves[0]
			assert.Equal(t, repo_model.RepoMoveQueued, m.State)
			assert.False(t, m.ReadOnly)
			htmlDoc = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", page), http.StatusOK).Body)
			htmlDoc.AssertElement(t, "#storage-move-form", false)
			htmlDoc.AssertElement(t, "#storage-moves[hx-get]", true)
			htmlDoc.AssertElement(t, fmt.Sprintf(`form[action$="/settings/storage/%d/cancel"]`, m.ID), true)
			inner := session.MakeRequest(t, NewRequest(t, "GET", page+"?list_inner=true"), http.StatusOK).Body.String()
			assert.Contains(t, inner, fmt.Sprintf("storage-move-%d", m.ID))
			assert.NotContains(t, inner, "<html")
			htmlDoc = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/user2/"+repo.Name), http.StatusOK).Body)
			htmlDoc.AssertElement(t, "#repo-move-banner", true)
			htmlDoc.AssertElement(t, "#repo-move-badge", false)
			admin := loginUser(t, "user1")
			assert.Contains(t, admin.MakeRequest(t, NewRequest(t, "GET", "/admin/storage/moves"), http.StatusOK).Body.String(), repo.FullName())
			session.MakeRequest(t, NewRequest(t, "GET", "/admin/storage/moves"), http.StatusForbidden)

			// a second move is refused with the service's reason
			session.MakeRequest(t, NewRequestWithValues(t, "POST", page, map[string]string{"target_share": "u-2"}), http.StatusSeeOther)
			assert.Contains(t, bwFlash(session), "being moved already")

			// cancel from the page
			session.MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("%s/%d/cancel", page, m.ID)), http.StatusSeeOther)
			require.NoError(t, repomove.Run(t.Context(), m.ID))
			assert.Equal(t, repo_model.RepoMoveCancelled, moveOf(m.ID).State)
			htmlDoc = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/user2/"+repo.Name), http.StatusOK).Body)
			htmlDoc.AssertElement(t, "#repo-move-banner", false)
			// the poll that sees it ended tells htmx to stop
			session.MakeRequest(t, NewRequest(t, "GET", page+"?list_inner=true"), 286)

			// while it copies, a push says so in git's output; during the switch the pages show the badge
			dir := clone(t, repo)
			session.MakeRequest(t, NewRequestWithValues(t, "POST", page, map[string]string{"target_share": "u-2"}), http.StatusSeeOther)
			moves, err = repo_model.FindRepoMoves(db.DefaultContext, repo.ID)
			require.NoError(t, err)
			m = moves[0]
			pushed, badge := false, false
			func() {
				defer test.MockVariableValue(&repomove.AfterStep, func(_ *repo_model.RepoMove, step string) error {
					switch {
					case step == repomove.StepFetched && !pushed:
						pushed = true
						_, err := gitIn(t, dir, "commit", "--allow-empty", "-m", "during the copy")
						require.NoError(t, err)
						out, err := gitIn(t, dir, "push", "origin", "HEAD:refs/heads/main")
						require.NoError(t, err, out)
						assert.Contains(t, out, repo_model.MoveRunningMessage)
					case step == repomove.StepReadOnly:
						badge = true
						htmlDoc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", "/user2/"+repo.Name+"/issues"), http.StatusOK).Body)
						htmlDoc.AssertElement(t, "#repo-move-badge", true)
					}
					return nil
				})()
				require.NoError(t, repomove.Run(t.Context(), m.ID))
			}()
			require.True(t, badge)
			require.True(t, pushed)
			done := moveOf(m.ID)
			assert.Equal(t, repo_model.RepoMoveDone, done.State)
			assert.Positive(t, done.BytesCopied)
			checkMoved(t, repo, "u-2")

			// after it, the page offers the rollback, and a push says nothing more
			_, err = gitIn(t, dir, "commit", "--allow-empty", "-m", "after the move")
			require.NoError(t, err)
			out, err := gitIn(t, dir, "push", "origin", "HEAD:refs/heads/main")
			require.NoError(t, err, out)
			assert.NotContains(t, out, repo_model.MoveRunningMessage)
			htmlDoc = NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", page), http.StatusOK).Body)
			htmlDoc.AssertElement(t, fmt.Sprintf(`form[action$="/settings/storage/%d/rollback"]`, done.ID), true)
			session.MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("%s/%d/rollback", page, done.ID)), http.StatusSeeOther)
			moves, err = repo_model.FindRepoMoves(db.DefaultContext, repo.ID)
			require.NoError(t, err)
			assert.Equal(t, done.ID, moves[0].RollbackOf)
			require.NoError(t, repomove.Run(t.Context(), moves[0].ID))
			checkMoved(t, repo, repostorage.LegacyShare)

			// another repository's move is not found through this one
			session.MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("/user2/%s/settings/storage/%d/cancel", newRepo(t, "move-page-other").Name, done.ID)), http.StatusNotFound)
		})

		t.Run("progress page, who sees what", func(t *testing.T) {
			// an organization owner gets the organization's shares and its projects, an outside collaborator who is an
			// admin of the repository none of them, nor a project name
			org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
			user5 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 5})
			orgRepo := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{
				Name: "move-page-org", Files: forgery.MapFS{"README.md": forgery.MapFile("# org")}, DefaultBranch: "main",
				Collaborators: map[*user_model.User]perm.AccessMode{user5: perm.AccessModeAdmin},
			})
			group, err := repo_model.CreateRepoGroup(db.DefaultContext, org3, "move-page-unseen", "")
			require.NoError(t, err)
			page := fmt.Sprintf("/org3/%s/settings/storage", orgRepo.Name)
			htmlDoc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", page), http.StatusOK).Body)
			htmlDoc.AssertElement(t, `#target_share option[value="o-3-direct"]`, true)
			htmlDoc.AssertElement(t, fmt.Sprintf(`#target_share option[value="p-%d"]`, group.ID), true)
			outside := loginUser(t, "user5")
			resp := outside.MakeRequest(t, NewRequest(t, "GET", page), http.StatusOK)
			assert.NotContains(t, resp.Body.String(), group.Name)
			NewHTMLParser(t, resp.Body).AssertElement(t, "#target_share", false)
			// a user's own share only for that user
			repo := newRepo(t, "move-page-collab")
			testCtx := NewAPITestContext(t, "user2", repo.Name, auth_model.AccessTokenScopeWriteRepository)
			doAPIAddCollaborator(testCtx, "user5", perm.AccessModeAdmin)(t)
			NewHTMLParser(t, outside.MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("/user2/%s/settings/storage", repo.Name)), http.StatusOK).Body).
				AssertElement(t, "#target_share", false)

			// the error of a failed move can hold paths of the server: only site admins read it
			failed := &repo_model.RepoMove{RepoID: repo.ID, Active: repo.ID, State: repo_model.RepoMoveFailed, TargetShare: "u-2", Error: "mkdir /srv/shares/secret-path: permission denied"}
			_, err = db.GetEngine(db.DefaultContext).Insert(failed)
			require.NoError(t, err)
			_, err = db.GetEngine(db.DefaultContext).ID(failed.ID).Cols("active").Update(&repo_model.RepoMove{Active: -failed.ID})
			require.NoError(t, err)
			ownPage := fmt.Sprintf("/user2/%s/settings/storage", repo.Name)
			body := session.MakeRequest(t, NewRequest(t, "GET", ownPage), http.StatusOK).Body.String()
			assert.NotContains(t, body, "secret-path")
			assert.Contains(t, body, repo_model.MoveFailedMessage)
			resp = MakeRequest(t, NewRequest(t, "GET", apiURL(repo, "")).AddTokenAuth(token), http.StatusOK)
			var list []api.RepoStorageMove
			DecodeJSON(t, resp, &list)
			require.Len(t, list, 1)
			assert.Equal(t, repo_model.MoveFailedMessage, list[0].Error)
			admin := loginUser(t, "user1")
			assert.Contains(t, admin.MakeRequest(t, NewRequest(t, "GET", ownPage), http.StatusOK).Body.String(), "secret-path")
			adminToken := getTokenForLoggedInUser(t, admin, auth_model.AccessTokenScopeReadRepository)
			resp = MakeRequest(t, NewRequest(t, "GET", apiURL(repo, "")).AddTokenAuth(adminToken), http.StatusOK)
			DecodeJSON(t, resp, &list)
			require.Len(t, list, 1)
			assert.Contains(t, list[0].Error, "secret-path")
		})

		// the writers that wait for a cutover rather than being refused leave a read-only repository alone too
		t.Run("read only, other writers", func(t *testing.T) {
			org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
			repo := newRepo(t, "move-ro-writers")
			dir := clone(t, repo)

			// a pull request from a fork, whose head is copied into the repository on every push to the fork
			require.NoError(t, repo.LoadOwner(db.DefaultContext))
			fork, err := repo_service.ForkRepositoryAndUpdates(db.DefaultContext, user2, org3, repo_service.ForkRepoOptions{BaseRepo: repo, Name: "move-ro-writers-fork"})
			require.NoError(t, err)
			forkURL := *u
			forkURL.Path = "/org3/" + fork.Name + ".git"
			forkURL.User = url.UserPassword("user2", token)
			forkDir := t.TempDir()
			mustGit(t, forkDir, "clone", forkURL.String(), ".")
			_, err = commit(t, forkDir, "feature", "fork feature")
			require.NoError(t, err)
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/user2/%s/pulls", repo.Name),
				&api.CreatePullRequestOption{Head: "org3:feature", Base: "main", Title: "from the fork"}).AddTokenAuth(token), http.StatusCreated)
			var apiPull api.PullRequest
			DecodeJSON(t, resp, &apiPull)
			pullRef := func() string {
				return mustGit(t, repo.RepoPath(), "rev-parse", fmt.Sprintf("refs/pull/%d/head", apiPull.Index))
			}

			// a merge queue rule and a stale build branch, which the cleanup deletes
			require.NoError(t, git_model.UpdateProtectBranch(db.DefaultContext, repo, &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "main", RequireMergeQueue: true}, git_model.WhitelistOptions{}))
			stale := "refs/heads/" + pull_model.MergeQueueBranchPrefix + "main/999999"
			mustGit(t, repo.RepoPath(), "update-ref", stale, tip(t, repo, "main"))

			// the pages offer the deletes before the move
			mustGit(t, dir, "push", "-q", "origin", "HEAD:refs/heads/gone")
			branches := fmt.Sprintf("/user2/%s/branches", repo.Name)
			file := fmt.Sprintf("/user2/%s/src/branch/main/README.md", repo.Name)
			htmlDoc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", branches), http.StatusOK).Body)
			htmlDoc.AssertElement(t, ".delete-branch-button", true)
			htmlDoc.AssertElement(t, "#branch-delete-selected", true)
			NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", file), http.StatusOK).Body).AssertElement(t, `a[href*="/_delete/"]`, true)

			resp = MakeRequest(t, NewRequestWithJSON(t, "POST", apiURL(repo, ""), &api.CreateRepoStorageMoveOption{TargetShare: "u-2", ReadOnly: true}).
				AddTokenAuth(token), http.StatusAccepted)
			var started api.RepoStorageMove
			DecodeJSON(t, resp, &started)
			checked := false
			var forkHead string
			defer stopAt(repomove.StepFetched, func(*repo_model.RepoMove) error {
				if checked {
					return nil
				}
				checked = true
				// a push to the fork doesn't reach the read-only repository
				before := pullRef()
				forkHead, err = commit(t, forkDir, "feature", "pushed during the move")
				require.NoError(t, err)
				require.Eventually(t, func() bool { return !pullTaskRunning() }, 30*time.Second, 50*time.Millisecond)
				assert.Equal(t, before, pullRef())

				// the stale build branch stays
				require.NoError(t, mergequeue.DeleteStaleBranches(db.DefaultContext))
				mustGit(t, repo.RepoPath(), "rev-parse", "--verify", stale)

				// the pages hide the deletes, which would be refused
				htmlDoc := NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", branches), http.StatusOK).Body)
				htmlDoc.AssertElement(t, ".delete-branch-button", false)
				htmlDoc.AssertElement(t, "#branch-delete-selected", false)
				NewHTMLParser(t, session.MakeRequest(t, NewRequest(t, "GET", file), http.StatusOK).Body).AssertElement(t, `a[href*="/_delete/"]`, false)
				return nil
			})()
			require.NoError(t, repomove.Run(t.Context(), started.ID))
			require.True(t, checked)
			repo = checkMoved(t, repo, "u-2")

			// once it has ended, the fork's head is copied and the cleanup runs
			assert.Equal(t, forkHead, pullRef())
			require.NoError(t, mergequeue.DeleteStaleBranches(db.DefaultContext))
			_, err = gitIn(t, repo.RepoPath(), "rev-parse", "--verify", stale)
			require.Error(t, err)
		})

		t.Run("read only, mirror sync", func(t *testing.T) {
			defer test.MockVariableValue(&setting.ImportLocalPaths, true)()
			_, err := db.GetEngine(db.DefaultContext).ID(user2.ID).Cols("allow_import_local").Update(&user_model.User{AllowImportLocal: true})
			require.NoError(t, err)
			defer func() {
				_, err := db.GetEngine(db.DefaultContext).ID(user2.ID).Cols("allow_import_local").Update(&user_model.User{AllowImportLocal: false})
				require.NoError(t, err)
			}()
			source := newRepo(t, "move-ro-mirror-source")
			mirror, err := repo_service.CreateRepositoryDirectly(db.DefaultContext, user2, user2, repo_service.CreateRepoOptions{
				Name: "move-ro-mirror", IsMirror: true, Status: repo_model.RepositoryBeingMigrated,
			})
			require.NoError(t, err)
			mirror, err = repo_service.MigrateRepositoryGitData(db.DefaultContext, user2, mirror, migration.MigrateOptions{
				RepoName: mirror.Name, Mirror: true, CloneAddr: source.RepoPath(),
			}, nil)
			require.NoError(t, err)
			_, err = commit(t, clone(t, source), "main", "to sync")
			require.NoError(t, err)
			old := tip(t, mirror, "main")
			_, err = db.GetEngine(db.DefaultContext).Where("repo_id = ?", mirror.ID).Cols("updated_unix").NoAutoTime().Update(&repo_model.Mirror{UpdatedUnix: 1})
			require.NoError(t, err)

			end := readOnlyMove(t, mirror)
			assert.False(t, mirror_service.SyncPullMirror(db.DefaultContext, mirror.ID))
			assert.Equal(t, old, tip(t, mirror, "main"), "a read-only mirror is not synced")
			assert.Greater(t, unittest.AssertExistsAndLoadBean(t, &repo_model.Mirror{RepoID: mirror.ID}).UpdatedUnix, timeutil.TimeStamp(1), "but touched, like an archived one")

			end()
			assert.True(t, mirror_service.SyncPullMirror(db.DefaultContext, mirror.ID))
			assert.Equal(t, tip(t, source, "main"), tip(t, mirror, "main"))
		})

		t.Run("permissions", func(t *testing.T) {
			repo := newRepo(t, "move-perm")
			// shares where user2 may not create repositories, ones gitdepo never makes, the legacy share
			for share, status := range map[string]int{
				"u-1": http.StatusConflict, "o-7-direct": http.StatusConflict, "p-99999": http.StatusConflict,
				"x-1": http.StatusConflict, "u-2/../u-1": http.StatusConflict, "": http.StatusUnprocessableEntity,
			} {
				MakeRequest(t, NewRequestWithJSON(t, "POST", apiURL(repo, ""), &api.CreateRepoStorageMoveOption{TargetShare: share}).
					AddTokenAuth(token), status)
			}
			unittest.AssertNotExistsBean(t, &repo_model.RepoMove{RepoID: repo.ID})
			// an admin of the repository only
			other := getTokenForLoggedInUser(t, loginUser(t, "user4"), auth_model.AccessTokenScopeWriteRepository)
			MakeRequest(t, NewRequestWithJSON(t, "POST", apiURL(repo, ""), &api.CreateRepoStorageMoveOption{TargetShare: "u-2"}).
				AddTokenAuth(other), http.StatusForbidden)
			MakeRequest(t, NewRequest(t, "GET", apiURL(repo, "")).AddTokenAuth(other), http.StatusForbidden)

			// an organization's repository stays in its organization's shares, also for its admins
			org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
			user4 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 4})
			orgRepo := forgery.CreateRepository(t, org3, &forgery.CreateRepositoryOptions{
				Name: "move-org", Files: forgery.MapFS{"README.md": forgery.MapFile("# org")}, DefaultBranch: "main",
				Collaborators: map[*user_model.User]perm.AccessMode{user4: perm.AccessModeAdmin},
			})
			orgURL := fmt.Sprintf("/api/v1/repos/org3/%s/storage/moves", orgRepo.Name)
			for _, share := range []string{"u-4", "u-2"} {
				MakeRequest(t, NewRequestWithJSON(t, "POST", orgURL, &api.CreateRepoStorageMoveOption{TargetShare: share}).AddTokenAuth(other), http.StatusConflict)
				MakeRequest(t, NewRequestWithJSON(t, "POST", orgURL, &api.CreateRepoStorageMoveOption{TargetShare: share}).AddTokenAuth(token), http.StatusConflict)
			}
			unittest.AssertNotExistsBean(t, &repo_model.RepoMove{RepoID: orgRepo.ID})
			resp := MakeRequest(t, NewRequestWithJSON(t, "POST", orgURL, &api.CreateRepoStorageMoveOption{TargetShare: "o-3-direct"}).AddTokenAuth(token), http.StatusAccepted)
			var m api.RepoStorageMove
			DecodeJSON(t, resp, &m)
			require.NoError(t, repomove.Run(t.Context(), m.ID))
			assert.Equal(t, repo_model.RepoMoveDone, moveOf(m.ID).State)
		})
	})
}
