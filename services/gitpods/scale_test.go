// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpods

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func mockScaleSettings(t *testing.T, kube *fakeKube) {
	mockGitPodSettings(t)
	t.Cleanup(test.MockVariableValue(&setting.GitPods.IdleTimeout, 2*time.Hour))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.WakeTimeout, 5*time.Second))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.AutoscaleMaxReplicas, 0))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.MinReplicas, 1))
	t.Cleanup(test.MockVariableValue(&wakePoll, 10*time.Millisecond))
	t.Cleanup(test.MockVariableValue(&Kube, Client(kube)))
	activity.Lock()
	clear(activity.written)
	clear(activity.inFlight)
	activity.Unlock()
}

// The first reconcile after the upgrade: shares whose activity is unknown are active now, never idle.
func TestIdleUnknownActivity(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	kube := newFakeKube()
	mockScaleSettings(t, kube)
	ctx := t.Context()
	setShare(t, 1, "p-1")
	require.NoError(t, Reconcile(ctx, kube))
	idleFor(t, "p-1", 3*time.Hour)
	_, err := db.GetEngine(ctx).Exec("UPDATE git_pod_share SET last_activity = 0 WHERE share = ?", "p-1")
	require.NoError(t, err)
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, repo_model.GitPodReady, podState(t, "p-1"))
	assert.Empty(t, kube.scaled())
	row, err := repo_model.GetGitPodShare(ctx, "p-1")
	require.NoError(t, err)
	assert.Less(t, time.Since(row.LastActivity.AsTime()), time.Minute, "counted from now")
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, repo_model.GitPodReady, podState(t, "p-1"), "and idle only after IDLE_TIMEOUT from now")
}

// A project's own idle time replaces IDLE_TIMEOUT for its shares; a project without one follows IDLE_TIMEOUT, and
// clearing it goes back to the site's.
func TestProjectIdleTimeout(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	kube := newFakeKube()
	mockScaleSettings(t, kube) // IDLE_TIMEOUT 2h
	ctx := t.Context()
	long := &repo_model.RepoGroup{ID: 1, OwnerID: 3, Name: "long", LowerName: "long"}
	short := &repo_model.RepoGroup{ID: 2, OwnerID: 3, Name: "short", LowerName: "short"}
	require.NoError(t, db.Insert(ctx, long, short))
	require.NoError(t, repo_model.SetRepoGroupGitPodIdleTimeout(ctx, long, 8*time.Hour))
	require.NoError(t, repo_model.SetRepoGroupGitPodIdleTimeout(ctx, short, 30*time.Minute))
	require.Error(t, repo_model.SetRepoGroupGitPodIdleTimeout(ctx, short, 5*time.Minute), "at least 10 minutes")
	setShare(t, 1, "p-1")
	setShare(t, 3, "p-2")
	setShare(t, 4, "p-3")
	require.NoError(t, Reconcile(ctx, kube))

	for _, share := range []string{"p-1", "p-2", "p-3"} {
		idleFor(t, share, time.Hour)
	}
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, []string{"gitdepo-git-p-2=0"}, kube.scaled(), "30 minutes")

	for _, share := range []string{"p-1", "p-3"} {
		idleFor(t, share, 3*time.Hour)
	}
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, repo_model.GitPodReady, podState(t, "p-1"), "8 hours")
	assert.Equal(t, repo_model.GitPodScaledToZero, podState(t, "p-3"), "IDLE_TIMEOUT")

	require.NoError(t, repo_model.SetRepoGroupGitPodIdleTimeout(ctx, long, time.Hour))
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, repo_model.GitPodScaledToZero, podState(t, "p-1"), "a shorter value takes effect in the next reconcile")

	// cleared: IDLE_TIMEOUT again; "Keep running" wins over an idle time
	require.NoError(t, repo_model.SetRepoGroupGitPodIdleTimeout(ctx, long, 0))
	require.NoError(t, repo_model.SetRepoGroupGitPodIdleTimeout(ctx, short, 0))
	require.NoError(t, repo_model.SetRepoGroupGitPodWarm(ctx, short, true))
	_, err := db.GetEngine(ctx).Exec("UPDATE git_pod_share SET state = ? WHERE share IN (?, ?)", repo_model.GitPodReady, "p-1", "p-2")
	require.NoError(t, err)
	idleFor(t, "p-1", time.Hour)
	idleFor(t, "p-2", time.Hour)
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, repo_model.GitPodReady, podState(t, "p-1"), "an hour is below IDLE_TIMEOUT")
	require.NoError(t, repo_model.SetRepoGroupGitPodIdleTimeout(ctx, short, 30*time.Minute))
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, repo_model.GitPodReady, podState(t, "p-2"), "kept running")
}

// A request waits for the activity write another request of the instance runs, and a failed write counts for
// nothing: no request is routed before its share's activity is stored.
func TestTouchWaitsForWrite(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	kube := newFakeKube()
	mockScaleSettings(t, kube)
	release := make(chan struct{})
	var calls atomic.Int32
	fail := atomic.Bool{}
	t.Cleanup(test.MockVariableValue(&touchShare, func(ctx context.Context, share string) error {
		calls.Add(1)
		<-release
		if fail.Load() {
			return errors.New("database gone")
		}
		return nil
	}))
	ctx := t.Context()
	first, second := make(chan struct{}), make(chan struct{})
	go func() { touch(ctx, "p-1"); close(first) }()
	assert.Eventually(t, func() bool { return calls.Load() == 1 }, 5*time.Second, time.Millisecond)
	go func() { touch(ctx, "p-1"); close(second) }()
	select {
	case <-second:
		t.Fatal("the second request went on before the write was stored")
	case <-time.After(100 * time.Millisecond):
	}
	fail.Store(true)
	release <- struct{}{}
	<-first
	// the write failed: the second request writes itself
	assert.Eventually(t, func() bool { return calls.Load() == 2 }, 5*time.Second, time.Millisecond)
	fail.Store(false)
	release <- struct{}{}
	<-second
	touch(ctx, "p-1")
	assert.EqualValues(t, 2, calls.Load(), "written within touchEvery")
}

// idleFor makes the share's last activity and state that old.
func idleFor(t *testing.T, share string, d time.Duration) {
	at := timeutil.TimeStamp(time.Now().Add(-d).Unix())
	_, err := db.GetEngine(t.Context()).Exec("UPDATE git_pod_share SET last_activity = ?, since = ? WHERE share = ?", at, at, share)
	require.NoError(t, err)
}

func podState(t *testing.T, share string) string {
	row, err := repo_model.GetGitPodShare(t.Context(), share)
	require.NoError(t, err)
	require.NotNil(t, row)
	return row.State
}

func TestIdleScaleDown(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	kube := newFakeKube()
	mockScaleSettings(t, kube)
	ctx := t.Context()
	setShare(t, 1, "p-1")
	setShare(t, 3, "p-2")
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, repo_model.GitPodReady, podState(t, "p-1"))
	assert.NotContains(t, deployment("p-1")["spec"], "replicas", "the apply never owns the replicas")

	idleFor(t, "p-1", time.Hour)
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, repo_model.GitPodReady, podState(t, "p-1"), "an hour is not idle")
	assert.Empty(t, kube.scaled())

	idleFor(t, "p-1", 3*time.Hour)
	idleFor(t, "p-2", 3*time.Hour)
	t.Run("not during a move", func(t *testing.T) {
		move := &repo_model.RepoMove{RepoID: 3, Active: 1, State: "copying", SourceShare: "p-3", SourceFolder: "x.git", TargetShare: "p-2", TargetFolder: "3.git"}
		require.NoError(t, db.Insert(ctx, move))
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, repo_model.GitPodReady, podState(t, "p-2"), "a move copies to the share")
		_, err := db.GetEngine(ctx).Exec("UPDATE repo_move SET active = ? WHERE id = ?", -move.ID, move.ID)
		require.NoError(t, err)
	})
	assert.Equal(t, repo_model.GitPodScaledToZero, podState(t, "p-1"))
	assert.Equal(t, []string{"gitdepo-git-p-1=0"}, kube.scaled())
	assert.Equal(t, 0, kube.replicas["gitdepo-git-p-1"])
	assert.Contains(t, kube.names(Deployments), "gitdepo-git-p-1", "scaled to zero, not deleted")

	t.Run("not with a request in flight", func(t *testing.T) {
		_, done, err := Use(ctx, "p-2")
		require.NoError(t, err)
		defer done()
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, repo_model.GitPodReady, podState(t, "p-2"), "the request touched the share")

		// a long request: the loop keeps touching it while the request runs
		idleFor(t, "p-2", 3*time.Hour)
		activity.Lock()
		clear(activity.written)
		activity.Unlock()
		defer test.MockVariableValue(&touchEvery, 20*time.Millisecond)()
		loopCtx, cancel := context.WithCancel(ctx)
		loopDone := make(chan struct{})
		go func() { defer close(loopDone); touchInFlight(loopCtx) }()
		stop := func() { cancel(); <-loopDone } // the loop reads touchEvery, which the deferred mock restores
		assert.Eventually(t, func() bool {
			row, err := repo_model.GetGitPodShare(db.DefaultContext, "p-2")
			return err == nil && time.Since(row.LastActivity.AsTime()) < time.Minute
		}, 5*time.Second, 10*time.Millisecond)
		stop()
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, repo_model.GitPodReady, podState(t, "p-2"))
	})

	t.Run("pinned warm", func(t *testing.T) {
		var ready atomic.Bool
		ready.Store(true)
		podServer(t, &ready)
		group := &repo_model.RepoGroup{ID: 1, OwnerID: 3, Name: "p", LowerName: "p"}
		require.NoError(t, db.Insert(ctx, group))
		require.NoError(t, repo_model.SetRepoGroupGitPodWarm(ctx, group, true))
		defer func() {
			require.NoError(t, repo_model.SetRepoGroupGitPodWarm(ctx, group, false))
		}()
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, repo_model.GitPodWaking, podState(t, "p-1"), "a pinned project is woken")
		assert.Equal(t, 1, kube.replicas["gitdepo-git-p-1"])
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, repo_model.GitPodReady, podState(t, "p-1"), "its pods are ready")
		idleFor(t, "p-1", 3*time.Hour)
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, repo_model.GitPodReady, podState(t, "p-1"), "never scaled down")
	})

	t.Run("repair", func(t *testing.T) {
		// replicas changed by hand: the state decides
		idleFor(t, "p-1", 3*time.Hour)
		require.NoError(t, Reconcile(ctx, kube))
		require.Equal(t, repo_model.GitPodScaledToZero, podState(t, "p-1"))
		kube.replicas["gitdepo-git-p-1"] = 2
		kube.replicas["gitdepo-git-p-2"] = 0
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, 0, kube.replicas["gitdepo-git-p-1"])
		assert.Equal(t, 1, kube.replicas["gitdepo-git-p-2"])
	})
}

// podServer is an in-process Git pod answering /healthz once ready is set.
func podServer(t *testing.T, ready *atomic.Bool) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" && ready.Load() {
			_, _ = w.Write([]byte("ok"))
			return
		}
		http.Error(w, "starting", http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(test.MockVariableValue(&gitpod.Address, func(string) string { return srv.URL }))
}

func TestWake(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	kube := newFakeKube()
	mockScaleSettings(t, kube)
	ctx := t.Context()
	setShare(t, 1, "p-1")
	require.NoError(t, Reconcile(ctx, kube))
	idleFor(t, "p-1", 3*time.Hour)
	require.NoError(t, Reconcile(ctx, kube))
	require.Equal(t, repo_model.GitPodScaledToZero, podState(t, "p-1"))
	var ready atomic.Bool
	podServer(t, &ready)

	t.Run("concurrent requests share one wake", func(t *testing.T) {
		const n = 8
		var wg sync.WaitGroup
		results := make([]bool, n)
		errs := make([]error, n)
		for i := range n {
			wg.Go(func() {
				var done func()
				results[i], done, errs[i] = Use(ctx, "p-1")
				done()
			})
		}
		assert.Eventually(t, func() bool { return len(kube.scaled()) > 1 }, 5*time.Second, 5*time.Millisecond)
		assert.Equal(t, repo_model.GitPodWaking, podState(t, "p-1"))
		ready.Store(true) // the pod started
		wg.Wait()
		for i := range n {
			require.NoError(t, errs[i])
			assert.True(t, results[i], "git goes to the woken pod")
		}
		assert.Equal(t, []string{"gitdepo-git-p-1=0", "gitdepo-git-p-1=1"}, kube.scaled(), "scaled up once")
		assert.Equal(t, repo_model.GitPodReady, podState(t, "p-1"))
		row, err := repo_model.GetGitPodShare(ctx, "p-1")
		require.NoError(t, err)
		assert.Less(t, time.Since(row.LastActivity.AsTime()), time.Minute, "the requests are activity")
	})

	t.Run("timeout", func(t *testing.T) {
		defer test.MockVariableValue(&setting.GitPods.WakeTimeout, 200*time.Millisecond)()
		ready.Store(false)
		idleFor(t, "p-1", 3*time.Hour)
		require.NoError(t, Reconcile(ctx, kube))
		require.Equal(t, repo_model.GitPodScaledToZero, podState(t, "p-1"))
		start := time.Now()
		inPod, done, err := Use(ctx, "p-1")
		done()
		assert.True(t, inPod)
		require.ErrorIs(t, err, gitpod.ErrUnavailable)
		assert.Less(t, time.Since(start), 5*time.Second)
		assert.Equal(t, repo_model.GitPodWaking, podState(t, "p-1"), "the pod keeps starting")

		// the next request within a minute waits for the same pod: no second scale-up
		scales := len(kube.scaled())
		ready.Store(true)
		inPod, done, err = Use(ctx, "p-1")
		done()
		require.NoError(t, err)
		assert.True(t, inPod)
		assert.Equal(t, repo_model.GitPodReady, podState(t, "p-1"))
		assert.Len(t, kube.scaled(), scales, "at most one scale-up a minute")
	})

	t.Run("waking for a minute is scaled up again", func(t *testing.T) {
		defer test.MockVariableValue(&setting.GitPods.WakeTimeout, 200*time.Millisecond)()
		ready.Store(false)
		idleFor(t, "p-1", 3*time.Hour)
		require.NoError(t, Reconcile(ctx, kube))
		_, done, err := Use(ctx, "p-1")
		done()
		require.ErrorIs(t, err, gitpod.ErrUnavailable)
		scales := len(kube.scaled())
		// in case the instance that woke it stopped before scaling: once the wake is a minute old
		_, err = db.GetEngine(ctx).Exec("UPDATE git_pod_share SET since = ? WHERE share = ?", time.Now().Add(-2*time.Minute).Unix(), "p-1")
		require.NoError(t, err)
		ready.Store(true)
		_, done, err = Use(ctx, "p-1")
		done()
		require.NoError(t, err)
		assert.Equal(t, append(kube.scaled()[:scales:scales], "gitdepo-git-p-1=1"), kube.scaled())
	})

	t.Run("too many waiters", func(t *testing.T) {
		defer test.MockVariableValue(&maxWakeWaiters, 0)()
		ready.Store(false)
		idleFor(t, "p-1", 3*time.Hour)
		require.NoError(t, Reconcile(ctx, kube))
		scales := len(kube.scaled())
		start := time.Now()
		_, done, err := Use(ctx, "p-1")
		done()
		require.ErrorIs(t, err, gitpod.ErrUnavailable)
		assert.Less(t, time.Since(start), time.Second, "answered at once")
		assert.Len(t, kube.scaled(), scales, "nothing scaled")
	})

	t.Run("one share at its cap doesn't block another", func(t *testing.T) {
		defer test.MockVariableValue(&maxShareWakeWaiters, 2)()
		defer test.MockVariableValue(&maxWakeWaiters, 3)()
		defer test.MockVariableValue(&setting.GitPods.WakeTimeout, time.Minute)()
		setShare(t, 2, "p-2")
		require.NoError(t, Reconcile(ctx, kube))
		idleFor(t, "p-1", 3*time.Hour)
		idleFor(t, "p-2", 3*time.Hour)
		require.NoError(t, Reconcile(ctx, kube))
		require.Equal(t, repo_model.GitPodScaledToZero, podState(t, "p-2"))
		// p-1's pod doesn't start, p-2's does
		var p1Ready atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/p-2/healthz" || r.URL.Path == "/p-1/healthz" && p1Ready.Load() {
				_, _ = w.Write([]byte("ok"))
				return
			}
			http.Error(w, "starting", http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		defer test.MockVariableValue(&gitpod.Address, func(share string) string { return srv.URL + "/" + share })()

		stuck, cancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				_, done, err := Use(stuck, "p-1")
				done()
				assert.ErrorIs(t, err, context.Canceled)
			})
		}
		assert.Eventually(t, func() bool {
			wakes.Lock()
			defer wakes.Unlock()
			return wakes.perShare["p-1"] == 2
		}, 5*time.Second, 5*time.Millisecond)

		start := time.Now()
		_, done, err := Use(ctx, "p-1")
		done()
		require.ErrorIs(t, err, gitpod.ErrUnavailable, "p-1 is at its cap")
		assert.Less(t, time.Since(start), time.Second, "answered at once")

		inPod, done, err := Use(ctx, "p-2")
		done()
		require.NoError(t, err, "a request under the caps gets through")
		assert.True(t, inPod)
		assert.Equal(t, repo_model.GitPodReady, podState(t, "p-2"))

		cancel()
		wg.Wait()
		wakes.Lock()
		assert.Empty(t, wakes.perShare)
		wakes.Unlock()
		// the wake outlives the requests that gave up: let it end, so later tests don't join it
		p1Ready.Store(true)
		assert.Eventually(t, func() bool {
			wakes.Lock()
			defer wakes.Unlock()
			return len(wakes.calls) == 0
		}, 5*time.Second, 5*time.Millisecond)
	})

	t.Run("a failed scale-up is tried again by the next request", func(t *testing.T) {
		defer test.MockVariableValue(&setting.GitPods.WakeTimeout, time.Second)()
		idleFor(t, "p-2", 3*time.Hour)
		require.NoError(t, Reconcile(ctx, kube))
		require.Equal(t, repo_model.GitPodScaledToZero, podState(t, "p-2"))
		kube.mu.Lock()
		kube.noScale = true
		kube.mu.Unlock()
		_, done, err := Use(ctx, "p-2")
		done()
		require.ErrorIs(t, err, gitpod.ErrUnavailable)
		assert.Equal(t, repo_model.GitPodScaledToZero, podState(t, "p-2"), "the state is put back")
		kube.mu.Lock()
		kube.noScale = false
		kube.mu.Unlock()
		ready.Store(true)
		inPod, done, err := Use(ctx, "p-2")
		done()
		require.NoError(t, err, "no minute's wait")
		assert.True(t, inPod)
	})

	t.Run("a share without pods runs on the main instances", func(t *testing.T) {
		inPod, done, err := Use(ctx, "p-404")
		done()
		require.NoError(t, err)
		assert.False(t, inPod)
	})
}

func TestAutoscaleLifecycle(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	kube := newFakeKube()
	mockScaleSettings(t, kube)
	t.Cleanup(test.MockVariableValue(&setting.GitPods.AutoscaleMaxReplicas, 4))
	ctx := t.Context()
	setShare(t, 1, "p-1")
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(HPAs))
	spec := kube.objs[HPAs]["gitdepo-git-p-1"]["spec"].(map[string]any)
	assert.Equal(t, 1, spec["minReplicas"])
	assert.Equal(t, 4, spec["maxReplicas"])
	assert.Equal(t, "gitdepo-git-p-1", spec["scaleTargetRef"].(map[string]any)["name"])
	assert.Empty(t, kube.names(PDBs), "no budget for one pod")

	// the autoscaler added pods: a budget keeps all but one through a drain, and the replicas are left to it
	kube.replicas["gitdepo-git-p-1"] = 3
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(PDBs))
	assert.Equal(t, 1, kube.objs[PDBs]["gitdepo-git-p-1"]["spec"].(map[string]any)["maxUnavailable"])
	assert.Equal(t, 3, kube.replicas["gitdepo-git-p-1"])
	kube.replicas["gitdepo-git-p-1"] = 1
	require.NoError(t, Reconcile(ctx, kube))
	assert.Empty(t, kube.names(PDBs))
	kube.replicas["gitdepo-git-p-1"] = 3
	require.NoError(t, Reconcile(ctx, kube))

	// idle: the autoscaler and budget go before the scale to zero, so the autoscaler's minimum can't bring it back
	idleFor(t, "p-1", 3*time.Hour)
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, repo_model.GitPodScaledToZero, podState(t, "p-1"))
	assert.Empty(t, kube.names(HPAs))
	assert.Empty(t, kube.names(PDBs))
	assert.Equal(t, 0, kube.replicas["gitdepo-git-p-1"])
	require.NoError(t, Reconcile(ctx, kube))
	assert.Empty(t, kube.names(HPAs), "none while scaled to zero")

	// woken: the autoscaler comes back once the share is ready
	var ready atomic.Bool
	ready.Store(true)
	podServer(t, &ready)
	_, done, err := Use(ctx, "p-1")
	done()
	require.NoError(t, err)
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(HPAs))

	// autoscaling turned off: the autoscaler goes at once and the share is back at one pod
	kube.replicas["gitdepo-git-p-1"] = 3
	defer test.MockVariableValue(&setting.GitPods.AutoscaleMaxReplicas, 0)()
	require.NoError(t, Reconcile(ctx, kube))
	assert.Empty(t, kube.names(HPAs))
	assert.Equal(t, 1, kube.replicas["gitdepo-git-p-1"])
}

// MIN_REPLICAS pods run while the share isn't scaled to zero, with a budget that keeps all but one through a drain.
func TestMinReplicas(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	kube := newFakeKube()
	mockScaleSettings(t, kube)
	t.Cleanup(test.MockVariableValue(&setting.GitPods.MinReplicas, 2))
	ctx := t.Context()
	setShare(t, 1, "p-1")
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, 2, kube.replicas["gitdepo-git-p-1"])
	assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(PDBs))
	assert.Empty(t, kube.names(HPAs))

	kube.replicas["gitdepo-git-p-1"] = 1 // changed by hand
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, 2, kube.replicas["gitdepo-git-p-1"])

	idleFor(t, "p-1", 3*time.Hour)
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, 0, kube.replicas["gitdepo-git-p-1"])
	assert.Empty(t, kube.names(PDBs))

	var ready atomic.Bool
	ready.Store(true)
	podServer(t, &ready)
	_, done, err := Use(ctx, "p-1")
	done()
	require.NoError(t, err)
	assert.Equal(t, 2, kube.replicas["gitdepo-git-p-1"], "woken at the minimum")

	// with the autoscaler: never below the minimum, and the rest is left to it
	defer test.MockVariableValue(&setting.GitPods.AutoscaleMaxReplicas, 4)()
	kube.replicas["gitdepo-git-p-1"] = 1
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, 2, kube.replicas["gitdepo-git-p-1"])
	assert.Equal(t, 2, kube.objs[HPAs]["gitdepo-git-p-1"]["spec"].(map[string]any)["minReplicas"])
	kube.replicas["gitdepo-git-p-1"] = 4
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, 4, kube.replicas["gitdepo-git-p-1"])
}

// Personal shares scale to zero after PERSONAL_IDLE_TIMEOUT, the others after IDLE_TIMEOUT.
func TestIdlePersonalShare(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	kube := newFakeKube()
	mockScaleSettings(t, kube)
	t.Cleanup(test.MockVariableValue(&setting.GitPods.PersonalIdleTimeout, 15*time.Minute))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{
		setting.GitPodShareOrgDirect: true, setting.GitPodSharePersonal: true,
	}))
	ctx := t.Context()
	setShare(t, 1, "u-2")
	setShare(t, 3, "o-3-direct")
	require.NoError(t, Reconcile(ctx, kube))
	idleFor(t, "u-2", 20*time.Minute)
	idleFor(t, "o-3-direct", 20*time.Minute)
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, repo_model.GitPodScaledToZero, podState(t, "u-2"))
	assert.Equal(t, repo_model.GitPodReady, podState(t, "o-3-direct"), "IDLE_TIMEOUT is 2h")
	assert.Equal(t, []string{"gitdepo-git-u-2=0"}, kube.scaled())

	// the next request wakes it, like a project share
	var ready atomic.Bool
	ready.Store(true)
	podServer(t, &ready)
	inPod, done, err := Use(ctx, "u-2")
	done()
	require.NoError(t, err)
	assert.True(t, inPod)
	assert.Equal(t, repo_model.GitPodReady, podState(t, "u-2"))
	assert.Equal(t, []string{"gitdepo-git-u-2=0", "gitdepo-git-u-2=1"}, kube.scaled())
}
