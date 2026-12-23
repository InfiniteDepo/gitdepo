// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	issues_model "forgejo.org/models/issues"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock"
	api "forgejo.org/modules/structs"
	"forgejo.org/services/forms"
	files_service "forgejo.org/services/repository/files"
	"forgejo.org/tests"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two instances merge the same pull request at once: with TEST_REDIS_SERVER, this instance and "the other one" are
// two Redis lockers with clients of their own, as two pods would be; without it, the other instance is the same
// memory locker. While the other instance holds the pull request's lock no merge runs; once it is released exactly
// one merge succeeds and the other is refused cleanly.
func TestGlobalLockPullMerge(t *testing.T) {
	defer tests.PrepareTestEnv(t)()

	this := globallock.DefaultLocker()
	other := this
	if host := os.Getenv("TEST_REDIS_SERVER"); host != "" {
		newClient := func() *redis.Client {
			c := redis.NewClient(&redis.Options{Addr: host})
			t.Cleanup(func() { _ = c.Close() })
			return c
		}
		this, other = globallock.NewRedisLocker(newClient()), globallock.NewRedisLocker(newClient())
	}
	globallock.Override.Store(&this)
	defer globallock.Override.Store(nil)

	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	_, err := files_service.ChangeRepoFiles(git.DefaultContext, repo, owner, &files_service.ChangeRepoFilesOptions{
		Files:     []*files_service.ChangeRepoFile{{Operation: "create", TreePath: "global-lock.txt", ContentReader: strings.NewReader("lock")}},
		Message:   "global lock",
		OldBranch: repo.DefaultBranch,
		NewBranch: "global-lock",
	})
	require.NoError(t, err)

	session := loginUser(t, owner.Name)
	token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteRepository)
	req := NewRequestWithJSON(t, "POST", "/api/v1/repos/user2/repo1/pulls", &api.CreatePullRequestOption{
		Head: "global-lock", Base: repo.DefaultBranch, Title: "global lock",
	}).AddTokenAuth(token)
	var created api.PullRequest
	DecodeJSON(t, MakeRequest(t, req, http.StatusCreated), &created)
	pr := unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{BaseRepoID: repo.ID, Index: created.Index})
	require.Eventually(t, func() bool {
		pr := &issues_model.PullRequest{ID: pr.ID}
		has, err := db.GetEngine(db.DefaultContext).Get(pr)
		return err == nil && has && pr.Status == issues_model.PullRequestStatusMergeable && !pullTaskRunning()
	}, 15*time.Second, 50*time.Millisecond)

	_, release, err := other.Lock(t.Context(), fmt.Sprintf("pull_working_%d", pr.ID))
	require.NoError(t, err)
	defer release()

	codes := make(chan int, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			req := NewRequestWithJSON(t, "POST", fmt.Sprintf("/api/v1/repos/user2/repo1/pulls/%d/merge", pr.Index),
				&forms.MergePullRequestForm{Do: string(repo_model.MergeStyleMerge)}).AddTokenAuth(token)
			codes <- MakeRequest(t, req, NoExpectedStatus).Code
		})
	}

	time.Sleep(time.Second)
	assert.Empty(t, codes, "no merge runs while the other instance holds the lock")
	pr = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
	assert.False(t, pr.HasMerged)

	release()
	wg.Wait()
	close(codes)
	var got []int
	for code := range codes {
		got = append(got, code)
	}
	assert.ElementsMatch(t, []int{http.StatusOK, http.StatusConflict}, got, "exactly one merge succeeds, the other is refused")
	pr = unittest.AssertExistsAndLoadBean(t, &issues_model.PullRequest{ID: pr.ID})
	assert.True(t, pr.HasMerged)
}
