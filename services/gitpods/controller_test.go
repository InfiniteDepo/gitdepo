// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpods

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	unittest.MainTest(m)
}

// fakeKube keeps objects in memory and selects them by their labels like the API server. A PVC is bound when it
// names no volume (a StorageClass provisions one) or names one of pvs.
type fakeKube struct {
	mu      sync.Mutex
	objs    map[Kind]map[string]Object
	pvs     map[string]bool
	applies int
}

func newFakeKube() *fakeKube {
	return &fakeKube{objs: map[Kind]map[string]Object{}, pvs: map[string]bool{}}
}

func (f *fakeKube) Apply(_ context.Context, kind Kind, name string, obj Object) (Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.objs[kind] == nil {
		f.objs[kind] = map[string]Object{}
	}
	f.objs[kind][name] = obj
	f.applies++
	stored := maps.Clone(obj)
	if kind == PVCs {
		volume, _ := obj["spec"].(map[string]any)["volumeName"].(string)
		phase := "Pending"
		if volume == "" || f.pvs[volume] {
			phase = "Bound"
		}
		stored["status"] = map[string]any{"phase": phase}
	}
	return stored, nil
}

func (f *fakeKube) setPV(name string, exists bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pvs[name] = exists
}

func (f *fakeKube) List(_ context.Context, kind Kind, selector string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for name, obj := range f.objs[kind] {
		labels, _ := obj["metadata"].(map[string]any)["labels"].(map[string]any)
		match := true
		for term := range strings.SplitSeq(selector, ",") {
			k, v, _ := strings.Cut(term, "=")
			match = match && labels[k] == v
		}
		if match {
			names = append(names, name)
		}
	}
	return names, nil
}

func (f *fakeKube) Delete(_ context.Context, kind Kind, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.objs[kind], name)
	return nil
}

func (f *fakeKube) names(kind Kind) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(maps.Keys(f.objs[kind]))
}

func (f *fakeKube) applied() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applies
}

func mockGitPodSettings(t *testing.T) {
	t.Cleanup(test.MockVariableValue(&setting.GitPods.Instance, "gitdepo"))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.Namespace, "gitdepo"))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.Image, "ghcr.io/infinitedepo/gitdepo:test"))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.StorageClass, "gitdepo-shares"))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.StorageSize, "100Gi"))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.SecretName, "gitdepo-git-pods"))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.MainURL, "http://gitdepo:3000/"))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.Port, 3000))
}

func setShare(t *testing.T, repoID int64, share string) {
	_, err := db.GetEngine(t.Context()).Exec("UPDATE repository SET storage_share = ?, storage_folder = ? WHERE id = ?", share, "x.git", repoID)
	require.NoError(t, err)
}

func TestReconcile(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	mockGitPodSettings(t)
	kube := newFakeKube()
	ctx := t.Context()

	// an object of another installation in the namespace is never touched
	other := deployment("p-99")
	other["metadata"].(map[string]any)["labels"].(map[string]any)[labelInstance] = "other"
	_, err := kube.Apply(ctx, Deployments, "git-p-99", other)
	require.NoError(t, err)

	require.NoError(t, Reconcile(ctx, kube))
	assert.Empty(t, kube.names(PVCs), "no repository is on a project share")
	assert.Equal(t, []string{"git-p-99"}, kube.names(Deployments))

	setShare(t, 1, "p-1")
	setShare(t, 2, "p-1")
	setShare(t, 3, "p-2")
	setShare(t, 4, "o-3-direct") // only project shares get Git pods
	setShare(t, 5, "u-2")
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, []string{"p-1", "p-2"}, kube.names(PVCs))
	assert.Equal(t, []string{"git-p-1", "git-p-2", "git-p-99"}, kube.names(Deployments))
	assert.Equal(t, []string{"git-p-1", "git-p-2"}, kube.names(Services))

	t.Run("deleted project", func(t *testing.T) {
		setShare(t, 3, "")
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"p-1"}, kube.names(PVCs))
		assert.Equal(t, []string{"git-p-1", "git-p-99"}, kube.names(Deployments))
		assert.Equal(t, []string{"git-p-1"}, kube.names(Services))
	})

	t.Run("move", func(t *testing.T) {
		// a project moved to another organization: its repositories move one by one from p-1 to p-1-o3
		move := &repo_model.RepoMove{RepoID: 1, Active: 1, State: "copying", SourceShare: "p-1", SourceFolder: "x.git", TargetShare: "p-1-o3", TargetFolder: "1.git"}
		require.NoError(t, db.Insert(ctx, move))
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"p-1", "p-1-o3"}, kube.names(PVCs), "the target's pod is ready before the switch")
		assert.Equal(t, []string{"git-p-1", "git-p-1-o3"}, kube.names(Services))

		// the switch of repository 1: the old copy is kept, repository 2 is still on p-1
		setShare(t, 1, "p-1-o3")
		_, err := db.GetEngine(ctx).Exec("UPDATE repo_move SET active = ?, state = 'done', retain_until = ? WHERE id = ?", -move.ID, timeutil.TimeStampNow()+3600, move.ID)
		require.NoError(t, err)
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"git-p-1", "git-p-1-o3"}, kube.names(Services))

		// repository 2 switched too: p-1 has no repository, its pods go; its volume stays while it keeps old copies
		setShare(t, 2, "p-1-o3")
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"git-p-1-o3"}, kube.names(Services))
		assert.Equal(t, []string{"git-p-1-o3", "git-p-99"}, kube.names(Deployments))
		assert.Equal(t, []string{"p-1", "p-1-o3"}, kube.names(PVCs))

		// the old copies are removed
		_, err = db.GetEngine(ctx).Exec("UPDATE repo_move SET retain_until = 0 WHERE id = ?", move.ID)
		require.NoError(t, err)
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"p-1-o3"}, kube.names(PVCs))
	})
}

func gitPodStates(t *testing.T) map[string]string {
	rows, err := repo_model.FindGitPodShares(t.Context())
	require.NoError(t, err)
	states := map[string]string{}
	for _, r := range rows {
		states[r.Share] = r.State
	}
	return states
}

func TestReconcilePersistentVolumes(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	mockGitPodSettings(t)
	t.Cleanup(test.MockVariableValue(&setting.GitPods.StorageClass, ""))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.PersistentVolumes, true))
	kube := newFakeKube()
	ctx := t.Context()
	setShare(t, 1, "p-1")
	setShare(t, 3, "p-2")
	kube.setPV("gitdepo-p-1", true)

	require.NoError(t, Reconcile(ctx, kube))
	spec := kube.objs[PVCs]["p-1"]["spec"].(map[string]any)
	assert.Equal(t, "gitdepo-p-1", spec["volumeName"], "bound to the operator's PV of the share")
	assert.Empty(t, spec["storageClassName"], "never provisioned by a StorageClass")
	assert.Equal(t, []string{"p-1", "p-2"}, kube.names(PVCs), "the claim waits for its PV")
	assert.Equal(t, []string{"git-p-1"}, kube.names(Deployments), "no Git pod without a bound volume")
	assert.Equal(t, []string{"git-p-1"}, kube.names(Services))
	assert.Equal(t, map[string]string{"p-1": repo_model.GitPodReady, "p-2": repo_model.GitPodNoVolume}, gitPodStates(t))
	has, err := repo_model.HasGitPod(ctx, "p-2")
	require.NoError(t, err)
	assert.False(t, has, "git for p-2 stays on the main instances")

	// the missing PV is logged when the state changes, not on every reconcile
	changed, err := repo_model.SetGitPodShares(ctx, gitPodStates(t))
	require.NoError(t, err)
	assert.Empty(t, changed)
	logChecker, cleanup := test.NewLogChecker(log.DEFAULT, log.WARN)
	defer cleanup()
	logChecker.Filter("PersistentVolume gitdepo-p-2")
	require.NoError(t, Reconcile(ctx, kube))
	filtered, _ := logChecker.Check(time.Second)
	assert.False(t, filtered[0], "logged once")

	t.Run("PV created", func(t *testing.T) {
		kube.setPV("gitdepo-p-2", true)
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"git-p-1", "git-p-2"}, kube.names(Deployments))
		assert.Equal(t, repo_model.GitPodReady, gitPodStates(t)["p-2"])
	})

	t.Run("PV lost", func(t *testing.T) {
		kube.setPV("gitdepo-p-1", false)
		logChecker, cleanup := test.NewLogChecker(log.DEFAULT, log.WARN)
		defer cleanup()
		logChecker.Filter("PersistentVolume gitdepo-p-1")
		require.NoError(t, Reconcile(ctx, kube))
		filtered, _ := logChecker.Check(time.Second)
		assert.True(t, filtered[0], "the lost volume is logged")
		assert.Equal(t, []string{"git-p-2"}, kube.names(Deployments), "the pods of a share without volume go")
		assert.Equal(t, []string{"git-p-2"}, kube.names(Services))
		assert.Equal(t, []string{"p-1", "p-2"}, kube.names(PVCs), "the claim stays for the PV to come back")
		assert.Equal(t, repo_model.GitPodNoVolume, gitPodStates(t)["p-1"])
	})

	t.Run("deleted project", func(t *testing.T) {
		setShare(t, 3, "")
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, map[string]string{"p-1": repo_model.GitPodNoVolume}, gitPodStates(t))
		assert.Equal(t, []string{"p-1"}, kube.names(PVCs))
	})
}

func TestDeploymentShape(t *testing.T) {
	mockGitPodSettings(t)
	d := deployment("p-7")
	spec := d["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	assert.Equal(t, false, spec["automountServiceAccountToken"], "the Git pods never talk to the API server")
	podSec := spec["securityContext"].(map[string]any)
	assert.Equal(t, true, podSec["runAsNonRoot"])
	assert.Equal(t, "RuntimeDefault", podSec["seccompProfile"].(map[string]any)["type"])
	c := spec["containers"].([]any)[0].(map[string]any)
	sec := c["securityContext"].(map[string]any)
	assert.Equal(t, false, sec["allowPrivilegeEscalation"])
	assert.Equal(t, []string{"ALL"}, sec["capabilities"].(map[string]any)["drop"])
	assert.Equal(t, []string{"/usr/local/bin/gitea", "git-pod", "--share", "p-7", "--listen", ":3000"}, c["args"])
	assert.Contains(t, c["volumeMounts"], map[string]any{"name": "share", "mountPath": setting.RepoSharesRoot() + "/p-7"})
	assert.Contains(t, spec["volumes"], map[string]any{"name": "share", "persistentVolumeClaim": map[string]any{"claimName": "p-7"}})
	for _, v := range spec["volumes"].([]any) {
		v := v.(map[string]any)
		assert.True(t, v["emptyDir"] != nil || v["persistentVolumeClaim"] != nil, "only volume types of the Restricted standard")
	}
	// the token key comes from the Secret, never as a value
	assert.Contains(t, c["env"], map[string]any{"name": "GITEA__GIT_PODS__TOKEN_KEY", "valueFrom": map[string]any{
		"secretKeyRef": map[string]any{"name": "gitdepo-git-pods", "key": "TOKEN_KEY"},
	}})
	assert.Equal(t, "gitdepo-shares", pvc("p-7")["spec"].(map[string]any)["storageClassName"])
}

func TestLeaderHandover(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	mockGitPodSettings(t)
	defer test.MockVariableValue(&leaderRetry, 10*time.Millisecond)()
	defer test.MockVariableValue(&setting.GitPods.ReconcileInterval, 10*time.Millisecond)()
	setShare(t, 1, "p-1")

	a, b := newFakeKube(), newFakeKube()
	ctxA, stopA := context.WithCancel(t.Context())
	doneA := make(chan struct{})
	go func() { Run(ctxA, a); close(doneA) }()
	assert.Eventually(t, func() bool { return a.applied() > 0 }, 5*time.Second, 10*time.Millisecond)

	ctxB, stopB := context.WithCancel(t.Context())
	doneB := make(chan struct{})
	go func() { Run(ctxB, b); close(doneB) }()
	assert.Never(t, func() bool { return b.applied() > 0 }, 200*time.Millisecond, 10*time.Millisecond, "one leader at a time")

	// the leader stops (shutdown): the other instance takes over
	stopA()
	<-doneA
	assert.Eventually(t, func() bool { return b.applied() > 0 }, 5*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"git-p-1"}, b.names(Deployments))
	stopB()
	<-doneB
}
