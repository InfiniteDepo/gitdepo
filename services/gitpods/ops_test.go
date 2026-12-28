// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpods

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/git"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gitpod.RunOp, through use, sends an operation to a ready Git pod, wakes a share scaled to zero only when asked to,
// and otherwise (Git pods off, no pod yet, pod down) runs it locally.
func TestRunOp(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	kube := newFakeKube()
	mockScaleSettings(t, kube)
	ctx := t.Context()
	setShare(t, 1, "p-1")

	var calls atomic.Int32
	var status atomic.Int32
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte("ok"))
			return
		}
		calls.Add(1)
		assert.Equal(t, "x.git", r.URL.Query().Get("folder"))
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte("from pod"))
	}))
	defer srv.Close()
	defer test.MockVariableValue(&gitpod.Address, func(string) string { return srv.URL })()

	op := gitpod.Op{Name: gitpod.OpBundle, Commit: strings.Repeat("a", 40)}
	run := func(t *testing.T, mayWake bool) (string, error) {
		repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
		var out bytes.Buffer
		err := gitpod.RunOp(ctx, repo.StorageShare, repo.StorageFolder, false, op, mayWake, &out, func() error {
			out.WriteString("local")
			return nil
		})
		return out.String(), err
	}
	expect := func(t *testing.T, mayWake bool, want string, wantCalls int32) {
		t.Helper()
		calls.Store(0)
		got, err := run(t, mayWake)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		assert.Equal(t, wantCalls, calls.Load())
	}

	t.Run("git pods off", func(t *testing.T) {
		defer test.MockVariableValue(&setting.GitPods.Enabled, false)()
		expect(t, true, "local", 0)
	})
	defer test.MockVariableValue(&setting.GitPods.Enabled, true)()
	t.Run("no pod yet", func(t *testing.T) { expect(t, true, "local", 0) })

	require.NoError(t, Reconcile(ctx, kube))
	require.Equal(t, repo_model.GitPodReady, podState(t, "p-1"))
	t.Run("ready", func(t *testing.T) {
		expect(t, false, "from pod", 1)
		expect(t, true, "from pod", 1)
		activity.Lock()
		assert.Empty(t, activity.inFlight, "the operation's activity ends with its output")
		activity.Unlock()
	})
	t.Run("pod down", func(t *testing.T) {
		defer test.MockVariableValue(&gitpod.Address, func(string) string { return "http://127.0.0.1:1" })()
		expect(t, false, "local", 0)
	})
	t.Run("pod answers 503", func(t *testing.T) {
		status.Store(http.StatusServiceUnavailable)
		defer status.Store(http.StatusOK)
		expect(t, false, "local", 1)
	})
	t.Run("commit not found", func(t *testing.T) {
		status.Store(http.StatusNotFound)
		defer status.Store(http.StatusOK)
		got, err := run(t, false)
		assert.True(t, git.IsErrNotExist(err), "%v", err)
		assert.Empty(t, got, "not run again locally")
	})

	idleFor(t, "p-1", 3*time.Hour)
	require.NoError(t, Reconcile(ctx, kube))
	require.Equal(t, repo_model.GitPodScaledToZero, podState(t, "p-1"))
	t.Run("scaled to zero, page view", func(t *testing.T) {
		expect(t, false, "local", 0)
		assert.Equal(t, repo_model.GitPodScaledToZero, podState(t, "p-1"), "not woken")
		assert.Equal(t, []string{"gitdepo-git-p-1=0"}, kube.scaled())
	})
	t.Run("scaled to zero, archive build", func(t *testing.T) {
		expect(t, true, "from pod", 1)
		assert.Equal(t, repo_model.GitPodReady, podState(t, "p-1"), "woken")
		assert.Equal(t, []string{"gitdepo-git-p-1=0", "gitdepo-git-p-1=1"}, kube.scaled())
	})
}
