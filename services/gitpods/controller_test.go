// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpods

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/gitpod"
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
// A Deployment keeps its replicas across applies (1 when created), like one applied without them; Scale sets them,
// and its pods are ready unless notReady.
type fakeKube struct {
	mu       sync.Mutex
	objs     map[Kind]map[string]Object
	pvs      map[string]bool
	replicas map[string]int
	scales   []string // name=replicas of every Scale
	notReady bool
	fail     string // Apply refuses objects of this name
	noDelete string // Delete refuses the Deployment of this name
	noList   string // List of this resource fails
	noScale  bool   // Scale fails
	applies  int
}

func newFakeKube() *fakeKube {
	return &fakeKube{objs: map[Kind]map[string]Object{}, pvs: map[string]bool{}, replicas: map[string]int{}}
}

func (f *fakeKube) Scale(_ context.Context, name string, replicas int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.objs[Deployments][name]; !ok || f.noScale {
		return fmt.Errorf("scale deployment %s: not found", name)
	}
	f.replicas[name] = replicas
	f.scales = append(f.scales, fmt.Sprintf("%s=%d", name, replicas))
	return nil
}

func (f *fakeKube) scaled() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.scales)
}

func (f *fakeKube) Apply(_ context.Context, kind Kind, name string, obj Object) (Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if name == f.fail {
		return nil, errors.New("refused")
	}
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
	if kind == Deployments {
		if _, ok := f.replicas[name]; !ok {
			f.replicas[name] = 1
		}
		spec := maps.Clone(obj["spec"].(map[string]any))
		spec["replicas"] = float64(f.replicas[name])
		stored["spec"] = spec
		ready := f.replicas[name]
		if f.notReady {
			ready = 0
		}
		stored["status"] = map[string]any{"readyReplicas": float64(ready)}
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
	if kind.Resource == f.noList {
		return nil, errors.New("list refused")
	}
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
	if kind == Deployments && name == f.noDelete {
		return errors.New("refused")
	}
	delete(f.objs[kind], name)
	if kind == Deployments {
		delete(f.replicas, name)
	}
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
	t.Cleanup(test.MockVariableValue(&setting.GitPods.TokenKey, strings.Repeat("k", 32)))
	t.Cleanup(test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true}))
	t.Cleanup(test.MockVariableValue(&gcGrace, 0))
	t.Cleanup(test.MockVariableValue(&gcRounds, 1))
	unwanted.Lock()
	clear(unwanted.since)
	unwanted.Unlock()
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
	_, err := kube.Apply(ctx, Deployments, "other-git-p-99", other)
	require.NoError(t, err)

	require.NoError(t, Reconcile(ctx, kube))
	assert.Empty(t, kube.names(PVCs), "no repository is on a project share")
	assert.Equal(t, []string{"other-git-p-99"}, kube.names(Deployments))

	setShare(t, 1, "p-1")
	setShare(t, 2, "p-1")
	setShare(t, 3, "p-2")
	setShare(t, 4, "o-3-direct") // only project shares get Git pods
	setShare(t, 5, "u-2")
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-2"}, kube.names(PVCs))
	assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-2", "other-git-p-99"}, kube.names(Deployments))
	assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-2"}, kube.names(Services))

	t.Run("deleted project", func(t *testing.T) {
		setShare(t, 3, "")
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(PVCs))
		assert.Equal(t, []string{"gitdepo-git-p-1", "other-git-p-99"}, kube.names(Deployments))
		assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(Services))
	})

	t.Run("move", func(t *testing.T) {
		// a project moved to another organization: its repositories move one by one from p-1 to p-1-o3
		move := &repo_model.RepoMove{RepoID: 1, Active: 1, State: "copying", SourceShare: "p-1", SourceFolder: "x.git", TargetShare: "p-1-o3", TargetFolder: "1.git"}
		require.NoError(t, db.Insert(ctx, move))
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-1-o3"}, kube.names(PVCs), "the target's pod is ready before the switch")
		assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-1-o3"}, kube.names(Services))

		// the switch of repository 1: the old copy is kept, repository 2 is still on p-1
		setShare(t, 1, "p-1-o3")
		_, err := db.GetEngine(ctx).Exec("UPDATE repo_move SET active = ?, state = 'done', retain_until = ? WHERE id = ?", -move.ID, timeutil.TimeStampNow()+3600, move.ID)
		require.NoError(t, err)
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-1-o3"}, kube.names(Services))

		// repository 2 switched too: p-1 has no repository, its pods go; its volume stays while it keeps old copies
		setShare(t, 2, "p-1-o3")
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"gitdepo-git-p-1-o3"}, kube.names(Services))
		assert.Equal(t, []string{"gitdepo-git-p-1-o3", "other-git-p-99"}, kube.names(Deployments))
		assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-1-o3"}, kube.names(PVCs))

		// the old copies are removed
		_, err = db.GetEngine(ctx).Exec("UPDATE repo_move SET retain_until = 0 WHERE id = ?", move.ID)
		require.NoError(t, err)
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"gitdepo-git-p-1-o3"}, kube.names(PVCs))
	})
}

// With SHARE_KINDS naming them, an organization's direct share and personal shares get Git pods like project shares,
// a repository moving between a project and the organization's direct share switches pods, and a deleted owner's
// share loses its objects.
func TestReconcileShareKinds(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	mockGitPodSettings(t)
	kube := newFakeKube()
	ctx := t.Context()
	setShare(t, 1, "p-1")
	setShare(t, 3, "o-3-direct")
	setShare(t, 4, "u-2")
	setShare(t, 5, "o-3") // not a share of any kind
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(Deployments), "project shares only by default")

	t.Cleanup(test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{
		setting.GitPodShareProject: true, setting.GitPodShareOrgDirect: true, setting.GitPodSharePersonal: true,
	}))
	require.NoError(t, Reconcile(ctx, kube))
	all := []string{"gitdepo-git-o-3-direct", "gitdepo-git-p-1", "gitdepo-git-u-2"}
	for _, kind := range []Kind{PVCs, Secrets, Deployments, Services} {
		assert.Equal(t, all, kube.names(kind), kind.Resource)
	}
	assert.Equal(t, map[string]string{"p-1": repo_model.GitPodReady, "o-3-direct": repo_model.GitPodReady, "u-2": repo_model.GitPodReady}, gitPodStates(t))
	dep := kube.objs[Deployments]["gitdepo-git-u-2"]
	assert.Equal(t, "u-2", dep["metadata"].(map[string]any)["labels"].(map[string]any)[labelShare])
	assert.Contains(t, fmt.Sprint(dep["spec"]), "--share u-2")

	t.Run("move between a project and the direct share", func(t *testing.T) {
		move := &repo_model.RepoMove{RepoID: 1, Active: 1, State: "copying", SourceShare: "p-1", SourceFolder: "x.git", TargetShare: "o-3-direct", TargetFolder: "1.git"}
		require.NoError(t, db.Insert(ctx, move))
		setShare(t, 3, "")
		require.NoError(t, Reconcile(ctx, kube))
		assert.Contains(t, kube.names(Deployments), "gitdepo-git-o-3-direct", "the target keeps its pods during the move")

		setShare(t, 1, "o-3-direct")
		_, err := db.GetEngine(ctx).Exec("UPDATE repo_move SET active = ?, state = 'done', retain_until = ? WHERE id = ?", -move.ID, timeutil.TimeStampNow()+3600, move.ID)
		require.NoError(t, err)
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"gitdepo-git-o-3-direct", "gitdepo-git-u-2"}, kube.names(Deployments), "p-1 has no repository left")
		assert.Equal(t, all, kube.names(PVCs), "p-1 keeps its volume while it holds the old copy")
		_, err = db.GetEngine(ctx).Exec("UPDATE repo_move SET retain_until = 0 WHERE id = ?", move.ID)
		require.NoError(t, err)
	})

	t.Run("deleted owner", func(t *testing.T) {
		setShare(t, 4, "")
		require.NoError(t, Reconcile(ctx, kube))
		for _, kind := range []Kind{PVCs, Secrets, Deployments, Services} {
			assert.Equal(t, []string{"gitdepo-git-o-3-direct"}, kube.names(kind), kind.Resource)
		}
		assert.Equal(t, map[string]string{"o-3-direct": repo_model.GitPodReady}, gitPodStates(t))
	})

	t.Run("kind turned off", func(t *testing.T) {
		restore := test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true})
		require.NoError(t, Reconcile(ctx, kube))
		for _, kind := range []Kind{Secrets, Deployments, Services} {
			assert.Empty(t, kube.names(kind), kind.Resource)
		}
		assert.Equal(t, map[string]string{"o-3-direct": repo_model.GitPodVolumeKept}, gitPodStates(t), "no Git pods, the volume is kept")
		assert.False(t, repo_model.GitPodHasPods(repo_model.GitPodVolumeKept))
		assert.Equal(t, []string{"gitdepo-git-o-3-direct"}, kube.names(PVCs), "the volume of a share with repositories stays")
		pvcObj := kube.objs[PVCs]["gitdepo-git-o-3-direct"]

		// a PVC list that fails keeps the old states and objects, and writes no row
		restore()
		require.NoError(t, Reconcile(ctx, kube))
		require.Equal(t, map[string]string{"o-3-direct": repo_model.GitPodReady}, gitPodStates(t))
		restore = test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true})
		kube.noList = PVCs.Resource
		require.ErrorContains(t, Reconcile(ctx, kube), "list refused")
		kube.noList = ""
		assert.Equal(t, map[string]string{"o-3-direct": repo_model.GitPodReady}, gitPodStates(t), "the old state stays")
		for _, kind := range []Kind{PVCs, Secrets, Deployments, Services} {
			assert.Equal(t, []string{"gitdepo-git-o-3-direct"}, kube.names(kind), kind.Resource)
		}
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, map[string]string{"o-3-direct": repo_model.GitPodVolumeKept}, gitPodStates(t))
		assert.Empty(t, kube.names(Deployments))

		// turned on again, the same PVC is used
		restore()
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"gitdepo-git-o-3-direct"}, kube.names(Deployments))
		assert.Equal(t, pvcObj, kube.objs[PVCs]["gitdepo-git-o-3-direct"])
		assert.Equal(t, map[string]string{"o-3-direct": repo_model.GitPodReady}, gitPodStates(t))
	})

	// a share of a kind that is off keeps its PVC while it is only a move's target or only keeps an old copy
	for _, c := range []struct {
		name string
		move repo_model.RepoMove
	}{
		{"move target only", repo_model.RepoMove{RepoID: 2, Active: 2, State: "copying", SourceShare: "p-1", SourceFolder: "y.git", TargetShare: "u-7", TargetFolder: "2.git"}},
		{"kept copy only", repo_model.RepoMove{RepoID: 2, Active: -1000, State: "done", RetainUntil: timeutil.TimeStampNow() + 3600, SourceShare: "u-8", SourceFolder: "2.git", TargetShare: "p-1", TargetFolder: "y.git"}},
	} {
		t.Run("kind turned off, "+c.name, func(t *testing.T) {
			move := c.move
			require.NoError(t, db.Insert(ctx, &move))
			share := move.TargetShare
			if move.Active < 0 {
				share = move.SourceShare
			}
			require.NoError(t, Reconcile(ctx, kube))
			require.Contains(t, kube.names(PVCs), gitpod.ServiceName(share), "the kind is on")
			restore := test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true, setting.GitPodShareOrgDirect: true})
			defer restore()
			require.NoError(t, Reconcile(ctx, kube))
			assert.Contains(t, kube.names(PVCs), gitpod.ServiceName(share), "the PVC stays")
			assert.NotContains(t, kube.names(Deployments), gitpod.ServiceName(share))
			_, err := db.GetEngine(ctx).Exec("DELETE FROM repo_move WHERE id = ?", move.ID)
			require.NoError(t, err)
			require.NoError(t, Reconcile(ctx, kube))
			assert.NotContains(t, kube.names(PVCs), gitpod.ServiceName(share), "gone once it holds nothing")
		})
	}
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
	kube.setPV("gitdepo-gitdepo-git-p-1", true)

	require.NoError(t, Reconcile(ctx, kube))
	spec := kube.objs[PVCs]["gitdepo-git-p-1"]["spec"].(map[string]any)
	assert.Equal(t, "gitdepo-gitdepo-git-p-1", spec["volumeName"], "bound to the operator's PV of the share")
	assert.Empty(t, spec["storageClassName"], "never provisioned by a StorageClass")
	assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-2"}, kube.names(PVCs), "the claim waits for its PV")
	assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(Deployments), "no Git pod without a bound volume")
	assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(Services))
	assert.Equal(t, map[string]string{"p-1": repo_model.GitPodReady, "p-2": repo_model.GitPodNoVolume}, gitPodStates(t))
	inPod, done, err := Use(ctx, "p-2")
	done()
	require.NoError(t, err)
	assert.False(t, inPod, "git for p-2 stays on the main instances")

	// the missing PV is logged when the state changes, not on every reconcile
	changed, err := repo_model.SetGitPodShares(ctx, gitPodStates(t))
	require.NoError(t, err)
	assert.Empty(t, changed)
	logChecker, cleanup := test.NewLogChecker(log.DEFAULT, log.WARN)
	defer cleanup()
	logChecker.Filter("PersistentVolume gitdepo-gitdepo-git-p-2")
	require.NoError(t, Reconcile(ctx, kube))
	filtered, _ := logChecker.Check(time.Second)
	assert.False(t, filtered[0], "logged once")

	t.Run("PV created", func(t *testing.T) {
		kube.setPV("gitdepo-gitdepo-git-p-2", true)
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-2"}, kube.names(Deployments))
		assert.Equal(t, repo_model.GitPodReady, gitPodStates(t)["p-2"])
	})

	t.Run("PV lost", func(t *testing.T) {
		kube.setPV("gitdepo-gitdepo-git-p-1", false)
		logChecker, cleanup := test.NewLogChecker(log.DEFAULT, log.WARN)
		defer cleanup()
		logChecker.Filter("PersistentVolume gitdepo-gitdepo-git-p-1")
		require.NoError(t, Reconcile(ctx, kube))
		filtered, _ := logChecker.Check(time.Second)
		assert.True(t, filtered[0], "the lost volume is logged")
		assert.Equal(t, []string{"gitdepo-git-p-2"}, kube.names(Deployments), "the pods of a share without volume go")
		assert.Equal(t, []string{"gitdepo-git-p-2"}, kube.names(Services))
		assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-2"}, kube.names(PVCs), "the claim stays for the PV to come back")
		assert.Equal(t, repo_model.GitPodNoVolume, gitPodStates(t)["p-1"])
	})

	t.Run("deleted project", func(t *testing.T) {
		setShare(t, 3, "")
		require.NoError(t, Reconcile(ctx, kube))
		assert.Equal(t, map[string]string{"p-1": repo_model.GitPodNoVolume}, gitPodStates(t))
		assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(PVCs))
	})
}

func TestReconcileGrace(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	mockGitPodSettings(t)
	t.Cleanup(test.MockVariableValue(&gcGrace, 10*time.Minute))
	t.Cleanup(test.MockVariableValue(&gcRounds, 3))
	clock := time.Unix(1_800_000_000, 0)
	t.Cleanup(test.MockVariableValue(&now, func() time.Time { return clock }))
	kube := newFakeKube()
	ctx := t.Context()
	setShare(t, 1, "p-1")
	setShare(t, 3, "p-2")
	require.NoError(t, Reconcile(ctx, kube))
	all := []string{"gitdepo-git-p-1", "gitdepo-git-p-2"}
	assert.Equal(t, all, kube.names(Secrets))

	setShare(t, 3, "")
	for range 3 {
		require.NoError(t, Reconcile(ctx, kube))
	}
	assert.Equal(t, all, kube.names(Deployments), "three reconciles alone are not enough")
	clock = clock.Add(9 * time.Minute)
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, all, kube.names(PVCs), "nor nine minutes")
	// wanted again: the grace starts over
	setShare(t, 3, "p-2")
	require.NoError(t, Reconcile(ctx, kube))
	setShare(t, 3, "")
	clock = clock.Add(5 * time.Minute)
	require.NoError(t, Reconcile(ctx, kube))
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, all, kube.names(Deployments))
	clock = clock.Add(5 * time.Minute)
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, all, kube.names(Deployments), "five minutes since it is unwanted again")
	clock = clock.Add(5 * time.Minute)
	require.NoError(t, Reconcile(ctx, kube))
	for _, kind := range []Kind{Deployments, Services, Secrets, PVCs} {
		assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(kind), kind.Resource)
	}
}

// A repository switching to its move's target between the reads of the moves and of the repositories: the target
// is wanted either way, so its objects are never deleted even without a grace.
func TestReconcileSwitchDuringRead(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	mockGitPodSettings(t)
	kube := newFakeKube()
	ctx := t.Context()
	setShare(t, 1, "p-1")
	move := &repo_model.RepoMove{RepoID: 1, Active: 1, State: "copying", SourceShare: "p-1", SourceFolder: "x.git", TargetShare: "p-1-o3", TargetFolder: "1.git"}
	require.NoError(t, db.Insert(ctx, move))
	require.NoError(t, Reconcile(ctx, kube))
	assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-1-o3"}, kube.names(Deployments))

	switched := false
	t.Cleanup(test.MockVariableValue(&afterMovesRead, func() {
		if !switched {
			switched = true
			setShare(t, 1, "p-1-o3")
			_, err := db.GetEngine(ctx).Exec("UPDATE repo_move SET active = ?, state = 'done', retain_until = ? WHERE id = ?", -move.ID, timeutil.TimeStampNow()+3600, move.ID)
			require.NoError(t, err)
		}
	}))
	require.NoError(t, Reconcile(ctx, kube))
	assert.True(t, switched)
	assert.Contains(t, kube.names(Deployments), "gitdepo-git-p-1-o3")
	assert.Contains(t, kube.names(PVCs), "gitdepo-git-p-1-o3")
}

// A share failing doesn't stop the others: it keeps its recorded state and its objects, the other shares are applied,
// recorded and deleted, and a refused delete doesn't stop the other deletes.
func TestReconcileErrors(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	mockGitPodSettings(t)
	kube := newFakeKube()
	ctx := t.Context()
	setShare(t, 1, "p-1")
	setShare(t, 3, "p-2")
	setShare(t, 4, "p-4")
	require.NoError(t, Reconcile(ctx, kube))
	setShare(t, 3, "p-3")
	setShare(t, 4, "")
	kube.fail = "gitdepo-git-p-1"
	kube.noDelete = "gitdepo-git-p-2"
	require.ErrorContains(t, Reconcile(ctx, kube), "refused")
	assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-2", "gitdepo-git-p-3"}, kube.names(Deployments),
		"the other shares are applied, the failing share keeps its pods, p-2's delete is refused")
	for _, kind := range []Kind{Services, Secrets, PVCs} {
		assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-2", "gitdepo-git-p-3"}, kube.names(kind),
			"%s: p-2 keeps its objects while its Deployment can't be deleted, p-4's go after the refusal", kind.Resource)
	}
	assert.Equal(t, map[string]string{"p-1": repo_model.GitPodReady, "p-3": repo_model.GitPodReady}, gitPodStates(t),
		"the failing share keeps its state")

	// a share that fails before it ever had pods gets no state
	setShare(t, 5, "p-5")
	kube.fail = "gitdepo-git-p-5"
	require.ErrorContains(t, Reconcile(ctx, kube), "refused")
	assert.NotContains(t, gitPodStates(t), "p-5")
	assert.Contains(t, gitPodStates(t), "p-1")

	kube.fail, kube.noDelete = "", ""
	require.NoError(t, Reconcile(ctx, kube))
	for _, kind := range []Kind{Deployments, PVCs} {
		assert.Equal(t, []string{"gitdepo-git-p-1", "gitdepo-git-p-3", "gitdepo-git-p-5"}, kube.names(kind), kind.Resource)
	}
}

// Without the pinned projects, the controller doesn't know which autoscalers and budgets to keep, so it deletes none.
func TestReconcileWarmProjectsError(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	mockGitPodSettings(t)
	t.Cleanup(test.MockVariableValue(&setting.GitPods.AutoscaleMaxReplicas, 3))
	kube := newFakeKube()
	ctx := t.Context()
	setShare(t, 1, "p-1")
	require.NoError(t, Reconcile(ctx, kube))
	kube.mu.Lock()
	kube.replicas["gitdepo-git-p-1"] = 2
	kube.mu.Unlock()
	require.NoError(t, Reconcile(ctx, kube))
	require.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(HPAs))
	require.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(PDBs))

	t.Cleanup(test.MockVariableValue(&gitPodProjects, func(context.Context) (map[int64]*repo_model.RepoGroup, error) {
		return nil, errors.New("database gone")
	}))
	require.ErrorContains(t, Reconcile(ctx, kube), "database gone")
	assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(HPAs))
	assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(PDBs))
	assert.Equal(t, []string{"gitdepo-git-p-1"}, kube.names(Deployments))
}

// The Git pods get the main instances' git settings, through environment-to-ini as the image's entrypoint applies it.
func TestGitPodGitSettings(t *testing.T) {
	mockGitPodSettings(t)
	t.Cleanup(test.MockVariableValue(&setting.GitConfig.Options, map[string]string{
		"core.logallrefupdates": "true", "receive.fsckobjects": "true", "http.extraheader": "Authorization: x",
	}))
	t.Cleanup(test.MockVariableValue(&setting.Git.Timeout.Clone, 123))
	c := deployment("p-7")["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	var envs []string
	for _, e := range c["env"].([]any) {
		e := e.(map[string]any)
		if v, ok := e["value"].(string); ok {
			envs = append(envs, e["name"].(string)+"="+v)
		}
	}
	cfg, err := setting.NewConfigProviderFromData("")
	require.NoError(t, err)
	setting.EnvironmentToConfig(cfg, envs)
	assert.Equal(t, "true", cfg.Section("git.config").Key("core.logallrefupdates").String())
	assert.Equal(t, "true", cfg.Section("git.config").Key("receive.fsckobjects").String())
	assert.False(t, cfg.Section("git.config").HasKey("http.extraheader"), "outbound settings stay on the main instances")
	assert.Equal(t, "123", cfg.Section("git.timeout").Key("CLONE").String())
	assert.Equal(t, setting.GitPods.Resources, c["resources"])
}

func TestDeploymentShape(t *testing.T) {
	mockGitPodSettings(t)
	d := deployment("p-7")
	spec := d["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	assert.Equal(t, false, spec["automountServiceAccountToken"], "the Git pods never talk to the API server")
	var keys []any
	for _, c := range spec["topologySpreadConstraints"].([]any) {
		c := c.(map[string]any)
		keys = append(keys, c["topologyKey"])
		assert.Equal(t, "ScheduleAnyway", c["whenUnsatisfiable"], "a preference: a small cluster still runs every pod")
	}
	assert.Equal(t, []any{"topology.kubernetes.io/zone", "kubernetes.io/hostname"}, keys)
	podSec := spec["securityContext"].(map[string]any)
	assert.Equal(t, true, podSec["runAsNonRoot"])
	assert.Equal(t, "RuntimeDefault", podSec["seccompProfile"].(map[string]any)["type"])
	c := spec["containers"].([]any)[0].(map[string]any)
	sec := c["securityContext"].(map[string]any)
	assert.Equal(t, false, sec["allowPrivilegeEscalation"])
	assert.Equal(t, []string{"ALL"}, sec["capabilities"].(map[string]any)["drop"])
	assert.Equal(t, []string{"/usr/bin/dumb-init", "--", "/usr/local/bin/gitea", "git-pod", "--share", "p-7", "--listen", ":3000"}, c["command"])
	assert.Contains(t, c["volumeMounts"], map[string]any{"name": "share", "mountPath": setting.RepoSharesRoot() + "/p-7"})
	assert.Contains(t, spec["volumes"], map[string]any{"name": "share", "persistentVolumeClaim": map[string]any{"claimName": "gitdepo-git-p-7"}})
	for _, v := range spec["volumes"].([]any) {
		v := v.(map[string]any)
		assert.True(t, v["emptyDir"] != nil || v["persistentVolumeClaim"] != nil, "only volume types of the Restricted standard")
	}
	// the pod gets only its share's key, from its own Secret, never TOKEN_KEY
	assert.NotContains(t, c, "args", "the command replaces the image's entrypoint, which writes the env to the ini")
	for _, e := range c["env"].([]any) {
		if name := e.(map[string]any)["name"].(string); strings.HasPrefix(name, "GITEA__") {
			assert.NotContains(t, name, "_KEY", "a key in a GITEA__ variable would end up in the ini")
		}
	}
	assert.Contains(t, c["env"], map[string]any{"name": gitpod.ShareKeyEnv, "valueFrom": map[string]any{
		"secretKeyRef": map[string]any{"name": "gitdepo-git-p-7", "key": "SHARE_KEY"},
	}})
	assert.NotContains(t, fmt.Sprint(c["env"]), "TOKEN_KEY")
	key, err := gitpod.ShareKey("p-7")
	require.NoError(t, err)
	assert.Equal(t, base64.StdEncoding.EncodeToString([]byte(key)), secret("p-7", key)["data"].(map[string]any)["SHARE_KEY"])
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
	// a reconcile applies the share's Secret and claim before its Deployment: wait for the Deployment itself
	assert.Eventually(t, func() bool { return slices.Equal([]string{"gitdepo-git-p-1"}, b.names(Deployments)) },
		5*time.Second, 10*time.Millisecond, "the other instance takes over and applies the Deployment")
	assert.Equal(t, []string{"gitdepo-git-p-1"}, b.names(Deployments))
	stopB()
	<-doneB
}
