// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	asymkey_model "forgejo.org/models/asymkey"
	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	"forgejo.org/models/db"
	git_model "forgejo.org/models/git"
	"forgejo.org/models/perm"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/services/gitpods"
	repo_service "forgejo.org/services/repository"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Git over HTTP of a repository in a project runs in the project's Git pod (here an in-process `git-pod` handler):
// a clone and a push go through it, the main instance only authenticates and authorizes, and the pod refuses tokens
// that aren't for its share. The relay takes only hook calls of repositories on the token's share.
func TestGitPodRouting(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		group, err := repo_model.CreateRepoGroup(ctx, org3, "podded", "")
		require.NoError(t, err)
		repo, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
			Name: "api", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID,
		})
		require.NoError(t, err)
		share := repo.StorageShare
		require.True(t, strings.HasPrefix(share, "p-"), share)

		defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
		defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("t", 32))()
		var mu sync.Mutex
		var served []string
		handler := gitpod.Handler(share, nil)
		pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			served = append(served, r.URL.Query().Get("service")+" "+r.URL.Query().Get("advertise"))
			mu.Unlock()
			handler.ServeHTTP(w, r)
		}))
		defer pod.Close()
		defer test.MockVariableValue(&gitpod.Address, func(s string) string {
			if s == share {
				return pod.URL
			}
			return "http://127.0.0.1:1" // nothing listens
		})()

		repoURL := *u
		repoURL.Path = "/" + org3.Name + "/podded/api.git"
		repoURL.User = url.UserPassword(user2.Name, userPassword)
		dst := t.TempDir()

		// until the controller made the pod (or while its volume is missing), git runs on the main instance's mount
		t.Run("no Git pod yet", func(t *testing.T) {
			defer test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })()
			// in this order: the admin page below needs the share without volume
			for _, state := range []string{"", repo_model.GitPodNoVolume} {
				states := map[string]string{}
				if state != "" {
					states[share] = state
				}
				_, err := repo_model.SetGitPodShares(ctx, states)
				require.NoError(t, err)
				doGitClone(t.TempDir(), &repoURL)(t)
			}
			// Site administration names the share and the PV it waits for
			resp := loginUser(t, "user1").MakeRequest(t, NewRequest(t, "GET", "/admin/storage"), http.StatusOK)
			assert.Contains(t, NewHTMLParser(t, resp.Body).Find("table.git-pods-no-volume").Text(), share)
		})
		_, err = repo_model.SetGitPodShares(ctx, map[string]string{share: repo_model.GitPodReady})
		require.NoError(t, err)

		t.Run("clone", doGitClone(dst, &repoURL))
		t.Run("push", func(t *testing.T) {
			doGitCreateBranch(dst, "from-pod")(t)
			doGitAddSomeCommits(dst, "from-pod")(t)
			doGitPushTestRepository(dst, "origin", "from-pod")(t)
			// the hooks ran: post-receive recorded the branch
			_, err := git_model.GetBranch(ctx, repo.ID, "from-pod")
			require.NoError(t, err)
		})
		mu.Lock()
		assert.Subset(t, served, []string{"upload-pack 1", "upload-pack ", "receive-pack 1", "receive-pack "})
		mu.Unlock()

		t.Run("clone again", doGitClone(t.TempDir(), &repoURL))

		advertise := func(token string) int {
			req, err := http.NewRequest(http.MethodPost, pod.URL+"/git?"+url.Values{"folder": {repo.StorageFolder}, "service": {"upload-pack"}, "advertise": {"1"}}.Encode(), nil)
			require.NoError(t, err)
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return resp.StatusCode
		}
		t.Run("pod refuses another project's token", func(t *testing.T) {
			for _, other := range []string{share + "-o9", "p-999999"} {
				token, err := gitpod.NewToken(other, repo.StorageFolder, "upload-pack", "", time.Now())
				require.NoError(t, err)
				assert.Equal(t, http.StatusUnauthorized, advertise(token), other)
			}
		})
		t.Run("pod takes a token once", func(t *testing.T) {
			token, err := gitpod.NewToken(share, repo.StorageFolder, "upload-pack", "", time.Now())
			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, advertise(token))
			assert.Equal(t, http.StatusUnauthorized, advertise(token), "replayed")
		})

		t.Run("pod unreachable", func(t *testing.T) {
			defer test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })()
			for _, service := range []string{"git-upload-pack", "git-receive-pack"} {
				req := NewRequest(t, "GET", "/"+org3.Name+"/podded/api.git/info/refs?service="+service).AddBasicAuth(user2.Name)
				resp := MakeRequest(t, req, NoExpectedStatus)
				assert.Equal(t, strconv.Itoa(gitpod.UnavailableRetryAfter), resp.Header().Get("Retry-After"))
				assert.Contains(t, resp.Body.String(), gitpod.UnavailableMessage)
			}
		})

		t.Run("relay", func(t *testing.T) {
			relay := func(token, path string) int {
				req, err := http.NewRequest(http.MethodPost, strings.TrimSuffix(u.String(), "/")+gitpod.RelayPrefix+path, strings.NewReader(`{}`))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				if token != "" {
					req.Header.Set("Authorization", "Bearer "+token)
				}
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				return resp.StatusCode
			}
			token, err := gitpod.NewRelayToken(share, time.Now())
			require.NoError(t, err)
			other, err := gitpod.NewRelayToken(share+"-o9", time.Now())
			require.NoError(t, err)
			hook := "/hook/push-audit/" + strconv.FormatInt(repo.ID, 10)

			assert.Equal(t, http.StatusOK, relay(token, hook))
			assert.Equal(t, http.StatusUnauthorized, relay("", hook))
			assert.Equal(t, http.StatusForbidden, relay(other, hook), "a repository on another share")
			assert.Equal(t, http.StatusForbidden, relay(token, "/hook/push-audit/1"), "a repository on the legacy share")
			assert.Equal(t, http.StatusForbidden, relay(token, "/ssh/authorized_keys"), "not a hook route")
			assert.Equal(t, http.StatusForbidden, relay(token, "/hook/foo/hook/push-audit/"+strconv.FormatInt(repo.ID, 10)))
			assert.NotEqual(t, http.StatusForbidden, relay(token, "/hook/set-default-branch/"+strconv.FormatInt(repo.ID, 10)+"/feature%2Fx"),
				"a branch name with a slash")
			gitToken, err := gitpod.NewToken(share, repo.StorageFolder, "receive-pack", "", time.Now())
			require.NoError(t, err)
			assert.Equal(t, http.StatusUnauthorized, relay(gitToken, hook), "a token of the other direction")

			defer test.MockVariableValue(&setting.GitPods.Enabled, false)()
			assert.Equal(t, http.StatusNotFound, relay(token, hook))
		})
	})
}

// With [git_pods] SHARE_KINDS naming them, an organization's direct share and a personal share get Git pods like
// a project share: a clone and a push go through the share's pod with its hooks, the relay takes only that share's
// repositories, and the storage page names the owner. With the default (project shares only) they stay on the main
// instances.
func TestGitPodOwnerShares(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		orgRepo, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
			Name: "direct-podded", Readme: "Default", AutoInit: true, DefaultBranch: "main",
		})
		require.NoError(t, err)
		userRepo, err := repo_service.CreateRepository(ctx, user2, user2, repo_service.CreateRepoOptions{
			Name: "personal-podded", Readme: "Default", AutoInit: true, DefaultBranch: "main",
		})
		require.NoError(t, err)
		require.Equal(t, "o-3-direct", orgRepo.StorageShare)
		require.Equal(t, "u-2", userRepo.StorageShare)

		defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
		defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("t", 32))()
		defer test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true})()
		var mu sync.Mutex
		served := map[string][]string{}
		pods := map[string]string{}
		for _, repo := range []*repo_model.Repository{orgRepo, userRepo} {
			share := repo.StorageShare
			handler := gitpod.Handler(share, nil)
			pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				served[share] = append(served[share], r.URL.Query().Get("service")+" "+r.URL.Query().Get("advertise"))
				mu.Unlock()
				handler.ServeHTTP(w, r)
			}))
			defer pod.Close()
			pods[share] = pod.URL
		}
		defer test.MockVariableValue(&gitpod.Address, func(s string) string {
			if a, ok := pods[s]; ok {
				return a
			}
			return "http://127.0.0.1:1" // nothing listens
		})()
		_, err = repo_model.SetGitPodShares(ctx, map[string]string{"o-3-direct": repo_model.GitPodReady, "u-2": repo_model.GitPodReady})
		require.NoError(t, err)

		repoURL := func(repo *repo_model.Repository) *url.URL {
			r := *u
			r.Path = "/" + repo.OwnerName + "/" + repo.Name + ".git"
			r.User = url.UserPassword(user2.Name, userPassword)
			return &r
		}

		t.Run("not routed by default", func(t *testing.T) {
			doGitClone(t.TempDir(), repoURL(orgRepo))(t)
			doGitClone(t.TempDir(), repoURL(userRepo))(t)
			mu.Lock()
			assert.Empty(t, served)
			mu.Unlock()
		})

		defer test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{
			setting.GitPodShareProject: true, setting.GitPodShareOrgDirect: true, setting.GitPodSharePersonal: true,
		})()
		for _, repo := range []*repo_model.Repository{orgRepo, userRepo} {
			t.Run(repo.StorageShare, func(t *testing.T) {
				dst := t.TempDir()
				doGitClone(dst, repoURL(repo))(t)
				doGitCreateBranch(dst, "from-pod")(t)
				doGitAddSomeCommits(dst, "from-pod")(t)
				doGitPushTestRepository(dst, "origin", "from-pod")(t)
				_, err := git_model.GetBranch(ctx, repo.ID, "from-pod")
				require.NoError(t, err, "the hooks ran")
				mu.Lock()
				assert.Subset(t, served[repo.StorageShare], []string{"upload-pack 1", "upload-pack ", "receive-pack 1", "receive-pack "})
				mu.Unlock()
			})
		}

		// git over SSH follows the same kinds: serv's session goes to the pod only for a share of a routed kind
		t.Run("ssh follows the share kinds", func(t *testing.T) {
			session := func(repo *repo_model.Repository) (ran bool, stdout string, pod int) {
				mu.Lock()
				before := len(served[repo.StorageShare])
				mu.Unlock()
				var out strings.Builder
				ran, exit, extra := private.ServGitPod(t.Context(), repo.ID, false, "git-upload-pack", "", strings.NewReader("0000"), &out, io.Discard)
				require.NoError(t, extra.Error)
				assert.Zero(t, exit)
				mu.Lock()
				defer mu.Unlock()
				return ran, out.String(), len(served[repo.StorageShare]) - before
			}
			for _, repo := range []*repo_model.Repository{orgRepo, userRepo} {
				ran, stdout, pod := session(repo)
				assert.True(t, ran, repo.StorageShare)
				assert.Contains(t, stdout, "refs/heads/main", "the ref advertisement")
				assert.Equal(t, 1, pod, repo.StorageShare)
			}
			defer test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true})()
			for _, repo := range []*repo_model.Repository{orgRepo, userRepo} {
				ran, stdout, pod := session(repo)
				assert.False(t, ran, "%s: serv runs git itself", repo.StorageShare)
				assert.Empty(t, stdout)
				assert.Zero(t, pod, repo.StorageShare)
			}
		})

		t.Run("relay", func(t *testing.T) {
			relay := func(share string, repoID int64) int {
				token, err := gitpod.NewRelayToken(share, time.Now())
				require.NoError(t, err)
				req, err := http.NewRequest(http.MethodPost, strings.TrimSuffix(u.String(), "/")+gitpod.RelayPrefix+"/hook/push-audit/"+strconv.FormatInt(repoID, 10), strings.NewReader(`{}`))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+token)
				resp, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				return resp.StatusCode
			}
			assert.Equal(t, http.StatusOK, relay("o-3-direct", orgRepo.ID))
			assert.Equal(t, http.StatusOK, relay("u-2", userRepo.ID))
			assert.Equal(t, http.StatusForbidden, relay("u-2", orgRepo.ID), "a repository on another share")
			assert.Equal(t, http.StatusForbidden, relay("o-3-direct", userRepo.ID), "a repository on another share")
			assert.Equal(t, http.StatusForbidden, relay("u-3", userRepo.ID), "another user's share")
			defer test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true})()
			assert.Equal(t, http.StatusUnauthorized, relay("u-2", userRepo.ID), "personal shares no longer routed")
		})

		t.Run("admin", func(t *testing.T) {
			resp := loginUser(t, "user1").MakeRequest(t, NewRequest(t, "GET", "/admin/storage"), http.StatusOK)
			page := NewHTMLParser(t, resp.Body)
			assert.Contains(t, page.Find(`table.git-pods tr[data-share="o-3-direct"]`).Text(), org3.Name)
			assert.Contains(t, page.Find(`table.git-pods tr[data-share="u-2"]`).Text(), user2.Name)
			assert.Contains(t, page.Find(".git-pods").Parent().Text(), "Personal shares are scaled to zero after")
		})
	})
}

// scaleKube is the API server of TestGitPodWake: scaling the share's Deployment up starts its in-process pod after a
// moment, like a pod that has to start.
type scaleKube struct {
	mu     sync.Mutex
	scales []string
	start  func()
}

func (k *scaleKube) Apply(context.Context, gitpods.Kind, string, gitpods.Object) (gitpods.Object, error) {
	return gitpods.Object{}, nil
}

func (k *scaleKube) List(context.Context, gitpods.Kind, string) ([]string, error) { return nil, nil }
func (k *scaleKube) Delete(context.Context, gitpods.Kind, string) error           { return nil }
func (k *scaleKube) Scale(_ context.Context, name string, replicas int) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.scales = append(k.scales, name+"="+strconv.Itoa(replicas))
	if replicas > 0 && k.start != nil {
		go func() { time.Sleep(300 * time.Millisecond); k.start() }()
	}
	return nil
}

func (k *scaleKube) scaled() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.scales)
}

// A push to a project share whose Git pods were scaled to zero wakes them: the main instance scales the Deployment
// up, waits for the pod to be ready and only then sends git to it. A pod that doesn't start in time is a 503 with
// Retry-After. A site admin pins a project warm on the storage page.
func TestGitPodWake(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		group, err := repo_model.CreateRepoGroup(ctx, org3, "sleepy", "")
		require.NoError(t, err)
		repo, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
			Name: "api", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID,
		})
		require.NoError(t, err)
		share := repo.StorageShare

		defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
		defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("t", 32))()
		defer test.MockVariableValue(&setting.GitPods.WakeTimeout, 20*time.Second)()
		var started atomic.Bool
		var mu sync.Mutex
		var served []string
		handler := gitpod.Handler(share, nil)
		pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !started.Load() {
				http.Error(w, "no endpoints", http.StatusServiceUnavailable) // the Service has no ready pod
				return
			}
			mu.Lock()
			served = append(served, r.URL.Path+" "+r.URL.Query().Get("service"))
			mu.Unlock()
			handler.ServeHTTP(w, r)
		}))
		defer pod.Close()
		defer test.MockVariableValue(&gitpod.Address, func(string) string { return pod.URL })()
		kube := &scaleKube{start: func() { started.Store(true) }}
		defer test.MockVariableValue(&gitpods.Kube, gitpods.Client(kube))()

		_, err = repo_model.SetGitPodShares(ctx, map[string]string{share: repo_model.GitPodReady})
		require.NoError(t, err)
		_, err = repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
		require.NoError(t, err)

		repoURL := *u
		repoURL.Path = "/" + org3.Name + "/sleepy/api.git"
		repoURL.User = url.UserPassword(user2.Name, userPassword)
		dst := t.TempDir()
		doGitClone(dst, &repoURL)(t)
		assert.Equal(t, []string{gitpod.ServiceName(share) + "=1"}, kube.scaled(), "woken once")
		row, err := repo_model.GetGitPodShare(ctx, share)
		require.NoError(t, err)
		assert.Equal(t, repo_model.GitPodReady, row.State)

		t.Run("push to a share scaled to zero", func(t *testing.T) {
			started.Store(false)
			_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
			require.NoError(t, err)
			mu.Lock()
			served = nil
			mu.Unlock()
			doGitCreateBranch(dst, "after-wake")(t)
			doGitAddSomeCommits(dst, "after-wake")(t)
			doGitPushTestRepository(dst, "origin", "after-wake")(t)
			_, err = git_model.GetBranch(ctx, repo.ID, "after-wake")
			require.NoError(t, err, "the push ran in the woken pod with its hooks")
			assert.Len(t, kube.scaled(), 2)
			mu.Lock()
			assert.Contains(t, served, "/git receive-pack", "git went to the pod, only once it was ready")
			mu.Unlock()
			row, err := repo_model.GetGitPodShare(ctx, share)
			require.NoError(t, err)
			assert.Equal(t, repo_model.GitPodReady, row.State)
			assert.Less(t, time.Since(row.LastActivity.AsTime()), time.Minute, "the push is activity")
		})

		t.Run("pod that doesn't start", func(t *testing.T) {
			defer test.MockVariableValue(&setting.GitPods.WakeTimeout, time.Second)()
			started.Store(false)
			kube.mu.Lock()
			kube.start = nil
			kube.mu.Unlock()
			_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
			require.NoError(t, err)
			for _, service := range []string{"git-upload-pack", "git-receive-pack"} {
				req := NewRequest(t, "GET", "/"+org3.Name+"/sleepy/api.git/info/refs?service="+service).AddBasicAuth(user2.Name)
				resp := MakeRequest(t, req, NoExpectedStatus)
				assert.Equal(t, strconv.Itoa(gitpod.UnavailableRetryAfter), resp.Header().Get("Retry-After"), service)
				assert.Contains(t, resp.Body.String(), gitpod.UnavailableMessage, service)
			}
		})

		t.Run("a push that times out at the request", func(t *testing.T) {
			// the ref advertisement found the pod; the pod was scaled down before the POST: a 503, not a refusal
			defer test.MockVariableValue(&setting.GitPods.WakeTimeout, time.Second)()
			_, err := db.GetEngine(ctx).Exec("UPDATE git_pod_share SET state = ?, since = ? WHERE share = ?", repo_model.GitPodScaledToZero, 1, share)
			require.NoError(t, err)
			req := NewRequestWithBody(t, "POST", "/"+org3.Name+"/sleepy/api.git/git-receive-pack", strings.NewReader("0000")).AddBasicAuth(user2.Name)
			req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
			resp := MakeRequest(t, req, http.StatusServiceUnavailable)
			assert.Equal(t, strconv.Itoa(gitpod.UnavailableRetryAfter), resp.Header().Get("Retry-After"))
		})

		t.Run("anonymous request to a private repository wakes nothing", func(t *testing.T) {
			_, err := db.GetEngine(ctx).Exec("UPDATE repository SET is_private = ? WHERE id = ?", true, repo.ID)
			require.NoError(t, err)
			defer func() {
				_, err := db.GetEngine(ctx).Exec("UPDATE repository SET is_private = ? WHERE id = ?", false, repo.ID)
				require.NoError(t, err)
			}()
			_, err = db.GetEngine(ctx).Exec("UPDATE git_pod_share SET state = ?, since = ? WHERE share = ?", repo_model.GitPodScaledToZero, 1, share)
			require.NoError(t, err)
			scales := len(kube.scaled())
			for _, service := range []string{"git-upload-pack", "git-receive-pack"} {
				MakeRequest(t, NewRequest(t, "GET", "/"+org3.Name+"/sleepy/api.git/info/refs?service="+service), http.StatusUnauthorized)
			}
			assert.Len(t, kube.scaled(), scales)
			row, err := repo_model.GetGitPodShare(ctx, share)
			require.NoError(t, err)
			assert.Equal(t, repo_model.GitPodScaledToZero, row.State)
		})

		t.Run("admin", func(t *testing.T) {
			since := auditSinceID(t)
			session := loginUser(t, "user1")
			resp := session.MakeRequest(t, NewRequest(t, "GET", "/admin/storage"), http.StatusOK)
			row := NewHTMLParser(t, resp.Body).Find(`table.git-pods tr[data-share="` + share + `"]`)
			assert.Contains(t, row.Text(), "sleepy")
			assert.Contains(t, row.Find(".git-pod-state").Text(), "Scaled to zero")
			_, err := db.GetEngine(ctx).Exec("UPDATE git_pod_share SET state = ? WHERE share = ?", repo_model.GitPodWaking, share)
			require.NoError(t, err)
			resp = session.MakeRequest(t, NewRequest(t, "GET", "/admin/storage"), http.StatusOK)
			row = NewHTMLParser(t, resp.Body).Find(`table.git-pods tr[data-share="` + share + `"]`)
			assert.Contains(t, row.Find(".git-pod-state").Text(), "Waking")

			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/storage/git-pods/pin", map[string]string{
				"project": strconv.FormatInt(group.ID, 10), "warm": "true",
			}), http.StatusSeeOther)
			pinned := unittest.AssertExistsAndLoadBean(t, &repo_model.RepoGroup{ID: group.ID})
			assert.True(t, pinned.GitPodWarm)
			e := adminOne(t, since, "admin.git_pod.pinned")
			assert.Equal(t, group.ID, e.TargetID)
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/storage/git-pods/pin", map[string]string{
				"project": strconv.FormatInt(group.ID, 10), "warm": "false",
			}), http.StatusSeeOther)
			adminOne(t, since, "admin.git_pod.unpinned")
			assert.False(t, unittest.AssertExistsAndLoadBean(t, &repo_model.RepoGroup{ID: group.ID}).GitPodWarm)

			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/storage/git-pods/pin", map[string]string{
				"project": "999999", "warm": "true",
			}), http.StatusNotFound)
			loginUser(t, "user2").MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/storage/git-pods/pin", map[string]string{
				"project": strconv.FormatInt(group.ID, 10), "warm": "true",
			}), http.StatusForbidden)
		})

		t.Run("idle time", func(t *testing.T) {
			since := auditSinceID(t)
			session := loginUser(t, "user1")
			idleCell := func() string {
				resp := session.MakeRequest(t, NewRequest(t, "GET", "/admin/storage"), http.StatusOK)
				return NewHTMLParser(t, resp.Body).Find(`table.git-pods tr[data-share="` + share + `"] .git-pod-idle span`).Text()
			}
			setIdle := func(v string, status int) {
				session.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/storage/git-pods/idle-timeout", map[string]string{
					"project": strconv.FormatInt(group.ID, 10), "idle_timeout": v,
				}), status)
			}
			assert.Contains(t, idleCell(), setting.GitPods.IdleTimeout.String())
			assert.Contains(t, idleCell(), "(site)")

			setIdle("8h", http.StatusSeeOther)
			assert.EqualValues(t, 8*3600, unittest.AssertExistsAndLoadBean(t, &repo_model.RepoGroup{ID: group.ID}).GitPodIdleTimeout)
			assert.Contains(t, idleCell(), "8h0m0s (project)")
			e := adminOne(t, since, "admin.git_pod.idle_timeout_changed")
			assert.Equal(t, group.ID, e.TargetID)
			assert.Contains(t, e.Data, `"before":{"idle_timeout":0}`)
			assert.Contains(t, e.Data, `"after":{"idle_timeout":28800}`)

			for _, bad := range []string{"5m", "soon", "-1h"} {
				setIdle(bad, http.StatusSeeOther)
				assert.EqualValues(t, 8*3600, unittest.AssertExistsAndLoadBean(t, &repo_model.RepoGroup{ID: group.ID}).GitPodIdleTimeout, bad)
			}
			setIdle("", http.StatusSeeOther)
			assert.Zero(t, unittest.AssertExistsAndLoadBean(t, &repo_model.RepoGroup{ID: group.ID}).GitPodIdleTimeout)
			assert.Contains(t, idleCell(), "(site)")

			loginUser(t, "user2").MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/storage/git-pods/idle-timeout", map[string]string{
				"project": strconv.FormatInt(group.ID, 10), "idle_timeout": "8h",
			}), http.StatusForbidden)
			session.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/storage/git-pods/idle-timeout", map[string]string{
				"project": "999999", "idle_timeout": "8h",
			}), http.StatusNotFound)
		})
	})
}

// Git over the built-in SSH server of a repository in a project runs in the project's Git pod too: serv still
// authenticates and authorizes the key and takes the slot and the lock, and the main instance streams git to the pod.
// A share scaled to zero is woken, but never for a key that may not run the command.
func TestGitPodSSHRouting(t *testing.T) {
	onApplicationRun(t, func(t *testing.T, u *url.URL) {
		defer test.MockVariableValue(&setting.RepoStorage.Layout, setting.RepoStorageByID)()
		ctx := audit_model.WithSystem(db.DefaultContext, "test")
		org3 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 3})
		user2 := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
		group, err := repo_model.CreateRepoGroup(ctx, org3, "sshpod", "")
		require.NoError(t, err)
		repo, err := repo_service.CreateRepository(ctx, user2, org3, repo_service.CreateRepoOptions{
			Name: "api", Readme: "Default", AutoInit: true, DefaultBranch: "main", GroupID: group.ID,
		})
		require.NoError(t, err)
		share := repo.StorageShare

		defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
		defer test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("t", 32))()
		defer test.MockVariableValue(&setting.GitPods.WakeTimeout, 20*time.Second)()
		var started atomic.Bool
		started.Store(true)
		var mu sync.Mutex
		var served []string
		handler := gitpod.Handler(share, nil)
		pod := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !started.Load() {
				http.Error(w, "no endpoints", http.StatusServiceUnavailable)
				return
			}
			mu.Lock()
			served = append(served, r.URL.Path+" "+r.URL.Query().Get("service"))
			mu.Unlock()
			handler.ServeHTTP(w, r)
		}))
		defer pod.Close()
		defer test.MockVariableValue(&gitpod.Address, func(string) string { return pod.URL })()
		kube := &scaleKube{start: func() { started.Store(true) }}
		defer test.MockVariableValue(&gitpods.Kube, gitpods.Client(kube))()
		servedSSH := func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := []string{}
			for _, s := range served {
				if strings.HasPrefix(s, "/ssh ") {
					out = append(out, s)
				}
			}
			served = nil
			return out
		}
		_, err = repo_model.SetGitPodShares(ctx, map[string]string{share: repo_model.GitPodReady})
		require.NoError(t, err)

		sshURL := createSSHUrl(org3.Name+"/sshpod/api.git", u)
		dst := t.TempDir()
		withKeyFile(t, "gitpod-ssh", func(keyFile string) {
			t.Run("add key", doAPICreateUserKey(NewAPITestContext(t, user2.Name, "", auth_model.AccessTokenScopeWriteUser), "gitpod-ssh", keyFile))

			t.Run("clone", doGitClone(dst, sshURL))
			t.Run("push", func(t *testing.T) {
				doGitCreateBranch(dst, "over-ssh")(t)
				doGitAddSomeCommits(dst, "over-ssh")(t)
				doGitPushTestRepository(dst, "origin", "over-ssh")(t)
				_, err := git_model.GetBranch(ctx, repo.ID, "over-ssh")
				require.NoError(t, err, "the hooks ran: post-receive recorded the branch")
			})
			assert.Equal(t, []string{"/ssh upload-pack", "/ssh receive-pack"}, servedSSH())

			t.Run("protocol v2 fetch", func(t *testing.T) {
				_, _, err := git.NewCommand(git.DefaultContext, "-c", "protocol.version=2", "fetch", "origin", "over-ssh").RunStdString(&git.RunOpts{Dir: dst})
				require.NoError(t, err)
				assert.Equal(t, []string{"/ssh upload-pack"}, servedSSH())
			})
			t.Run("upload-archive", func(t *testing.T) {
				out, _, err := git.NewCommand(git.DefaultContext, "archive", "--format=tar").AddOptionFormat("--remote=%s", sshURL.String()).
					AddArguments("main", "README.md").RunStdString(&git.RunOpts{Dir: dst})
				require.NoError(t, err)
				assert.Contains(t, out, "api")
				assert.Equal(t, []string{"/ssh upload-archive"}, servedSSH())
			})
			t.Run("push refused by the pre-receive hook", func(t *testing.T) {
				require.NoError(t, git_model.UpdateProtectBranch(ctx, repo, &git_model.ProtectedBranch{RepoID: repo.ID, RuleName: "main"}, git_model.WhitelistOptions{}))
				stderr := doGitPushTestRepositoryFail(t, dst, "origin", "over-ssh:main")
				assert.Contains(t, stderr, "Not allowed to push to protected branch main")
				assert.Equal(t, []string{"/ssh receive-pack"}, servedSSH(), "refused in the pod by the hook")
			})

			t.Run("wake", func(t *testing.T) {
				started.Store(false)
				_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
				require.NoError(t, err)
				doGitClone(t.TempDir(), sshURL)(t)
				assert.Equal(t, []string{gitpod.ServiceName(share) + "=1"}, kube.scaled(), "woken once")
				assert.Equal(t, []string{"/ssh upload-pack"}, servedSSH())
				row, err := repo_model.GetGitPodShare(ctx, share)
				require.NoError(t, err)
				assert.Equal(t, repo_model.GitPodReady, row.State)
				assert.Less(t, time.Since(row.LastActivity.AsTime()), time.Minute, "the clone is activity")
			})
			t.Run("pod that doesn't start", func(t *testing.T) {
				defer test.MockVariableValue(&setting.GitPods.WakeTimeout, time.Second)()
				started.Store(false)
				kube.mu.Lock()
				kube.start = nil
				kube.mu.Unlock()
				defer func() {
					kube.mu.Lock()
					kube.start = func() { started.Store(true) }
					kube.mu.Unlock()
				}()
				_, err := repo_model.SetGitPodState(ctx, share, repo_model.GitPodScaledToZero, repo_model.GitPodReady)
				require.NoError(t, err)
				_, stderr, err := git.NewCommand(git.DefaultContext, "ls-remote").AddDynamicArguments(sshURL.String()).RunStdString(&git.RunOpts{Dir: dst})
				require.Error(t, err)
				assert.Contains(t, stderr, gitpod.UnavailableMessage)
				assert.Empty(t, servedSSH())
			})
			// serv's ServCommand call waits for the wake, also past the usual timeout of an internal request
			t.Run("wake longer than an internal request may take", func(t *testing.T) {
				defer test.MockVariableValue(&private.InternalTimeout, 100*time.Millisecond)()
				started.Store(false)
				_, err := repo_model.SetGitPodShares(ctx, map[string]string{share: repo_model.GitPodScaledToZero})
				require.NoError(t, err)
				key := unittest.AssertExistsAndLoadBean(t, &asymkey_model.PublicKey{OwnerID: user2.ID, Name: "gitpod-ssh"})
				results, extra := private.ServCommand(t.Context(), key.ID, org3.Name, "sshpod/api", perm.AccessModeRead, "127.0.0.1", "git-upload-pack")
				require.NoError(t, extra.Error)
				assert.True(t, results.GitPod)
				assert.True(t, started.Load(), "the pod started (300 ms) before ServCommand answered")
			})
		})

		// the share lost its Git pods after serv was told to use them: serv runs git itself, with all of its stdin
		t.Run("no Git pod by the time serv sends the session", func(t *testing.T) {
			started.Store(true)
			var stdout, stderr strings.Builder
			stdin := strings.NewReader("0000")
			for _, state := range []string{repo_model.GitPodNoVolume, repo_model.GitPodReady} {
				_, err := repo_model.SetGitPodShares(ctx, map[string]string{share: state})
				require.NoError(t, err)
				ran, exit, extra := private.ServGitPod(t.Context(), repo.ID, false, "git-upload-pack", "", stdin, &stdout, &stderr)
				require.NoError(t, extra.Error)
				if state == repo_model.GitPodNoVolume {
					assert.False(t, ran)
					assert.Equal(t, 4, stdin.Len(), "nothing of stdin was sent")
					assert.Empty(t, servedSSH())
					continue
				}
				assert.True(t, ran)
				assert.Zero(t, exit)
				assert.Contains(t, stdout.String(), "refs/heads/main", "the ref advertisement")
				assert.Equal(t, []string{"/ssh upload-pack"}, servedSSH())
			}
			_, _, extra := private.ServGitPod(t.Context(), repo.ID, false, "git-lfs-authenticate", "", strings.NewReader(""), io.Discard, io.Discard)
			assert.Equal(t, http.StatusBadRequest, extra.StatusCode)
		})

		// a key that may not run the command wakes nothing and never reaches the pod (a key with read access may push:
		// AGit needs only read, so the pre-receive hook in the pod decides)
		_, err = db.GetEngine(ctx).Exec("UPDATE repository SET is_private = ? WHERE id = ?", true, repo.ID)
		require.NoError(t, err)
		_, err = db.GetEngine(ctx).Exec("UPDATE git_pod_share SET state = ?, since = ? WHERE share = ?", repo_model.GitPodScaledToZero, 1, share)
		require.NoError(t, err)
		scales := len(kube.scaled())
		withKeyFile(t, "gitpod-ssh-user5", func(keyFile string) {
			t.Run("add key", doAPICreateUserKey(NewAPITestContext(t, "user5", "", auth_model.AccessTokenScopeWriteUser), "gitpod-ssh-user5", keyFile))
			doGitSetRemoteURL(dst, "origin", sshURL)(t)
			t.Run("push of a key without access", func(t *testing.T) {
				stderr := doGitPushTestRepositoryFail(t, dst, "origin", "over-ssh:user5")
				assert.Contains(t, stderr, "Cannot find repository")
			})
			t.Run("clone of a key without access", doGitCloneFail(sshURL))
		})
		withKeyFile(t, "gitpod-ssh-unknown", func(string) {
			t.Run("clone with an unknown key", doGitCloneFail(sshURL))
		})
		assert.Len(t, kube.scaled(), scales, "nothing woken")
		assert.Empty(t, servedSSH())
		row, err := repo_model.GetGitPodShare(ctx, share)
		require.NoError(t, err)
		assert.Equal(t, repo_model.GitPodScaledToZero, row.State)
	})
}
