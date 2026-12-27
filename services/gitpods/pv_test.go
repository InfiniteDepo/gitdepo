// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpods

import (
	"strings"
	"testing"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func decodePVs(t *testing.T, out string) map[string]map[string]any {
	pvs := map[string]map[string]any{}
	dec := yaml.NewDecoder(strings.NewReader(out))
	for {
		var pv map[string]any
		if err := dec.Decode(&pv); err != nil {
			break
		}
		if pv != nil {
			pvs[pv["metadata"].(map[string]any)["name"].(string)] = pv
		}
	}
	return pvs
}

func TestPVManifests(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	mockGitPodSettings(t)
	t.Cleanup(test.MockVariableValue(&setting.GitPods.PersistentVolumes, true))
	setShare(t, 1, "p-1")
	setShare(t, 3, "p-2")
	setShare(t, 4, "o-3-direct") // no Git pods and no PV unless SHARE_KINDS names org_direct
	ctx := t.Context()

	t.Run("local", func(t *testing.T) {
		var out strings.Builder
		require.Error(t, PVManifests(ctx, &out, PVOptions{}), "the NFS export is needed")
		require.NoError(t, PVManifests(ctx, &out, PVOptions{NFSServer: "nfs.example", NFSPath: "/export/shares"}))
		pvs := decodePVs(t, out.String())
		require.Len(t, pvs, 2)
		assert.NotContains(t, pvs, "gitdepo-gitdepo-git-o-3-direct", "a kind that was never on gives no PV")
		spec := pvs["gitdepo-gitdepo-git-p-1"]["spec"].(map[string]any)
		assert.Equal(t, map[string]any{"namespace": "gitdepo", "name": "gitdepo-git-p-1"}, spec["claimRef"], "only the share's PVC binds it")
		assert.Equal(t, "Retain", spec["persistentVolumeReclaimPolicy"])
		assert.Empty(t, spec["storageClassName"])
		assert.Contains(t, spec["mountOptions"], "hard")
		assert.Equal(t, map[string]any{"server": "nfs.example", "share": "/export/shares", "subDir": "p-1"},
			spec["csi"].(map[string]any)["volumeAttributes"])
		assert.Contains(t, pvs, "gitdepo-gitdepo-git-p-2")
	})

	t.Run("organization direct share routed", func(t *testing.T) {
		t.Cleanup(test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true, setting.GitPodShareOrgDirect: true}))
		var out strings.Builder
		require.NoError(t, PVManifests(ctx, &out, PVOptions{NFSServer: "nfs.example", NFSPath: "/export/shares"}))
		pvs := decodePVs(t, out.String())
		require.Len(t, pvs, 3)
		spec := pvs["gitdepo-gitdepo-git-o-3-direct"]["spec"].(map[string]any)
		assert.Equal(t, map[string]any{"namespace": "gitdepo", "name": "gitdepo-git-o-3-direct"}, spec["claimRef"])
		assert.Equal(t, "o-3-direct", spec["csi"].(map[string]any)["volumeAttributes"].(map[string]any)["subDir"])
	})

	t.Run("kind turned off with its PVC", func(t *testing.T) {
		kube := newFakeKube()
		for _, pv := range []string{"gitdepo-gitdepo-git-p-1", "gitdepo-gitdepo-git-p-2", "gitdepo-gitdepo-git-o-3-direct"} {
			kube.setPV(pv, true)
		}
		restore := test.MockVariableValue(&setting.GitPods.ShareKinds, map[string]bool{setting.GitPodShareProject: true, setting.GitPodShareOrgDirect: true})
		require.NoError(t, Reconcile(ctx, kube))
		restore()
		// before the controller saw the kind go, the row still holds the old state
		var before strings.Builder
		require.NoError(t, PVManifests(ctx, &before, PVOptions{NFSServer: "nfs.example", NFSPath: "/export/shares"}))
		assert.Contains(t, decodePVs(t, before.String()), "gitdepo-gitdepo-git-o-3-direct", "a share still marked ready keeps its PV")
		require.NoError(t, Reconcile(ctx, kube))
		require.Contains(t, kube.names(PVCs), "gitdepo-git-o-3-direct")
		var out strings.Builder
		require.NoError(t, PVManifests(ctx, &out, PVOptions{NFSServer: "nfs.example", NFSPath: "/export/shares"}))
		pvs := decodePVs(t, out.String())
		require.Len(t, pvs, 3)
		assert.Contains(t, pvs, "gitdepo-gitdepo-git-o-3-direct", "the kept PVC keeps its PV")

		// once the share holds nothing, its PV goes with its PVC
		setShare(t, 4, "")
		require.NoError(t, Reconcile(ctx, kube))
		out.Reset()
		require.NoError(t, PVManifests(ctx, &out, PVOptions{NFSServer: "nfs.example", NFSPath: "/export/shares"}))
		assert.NotContains(t, decodePVs(t, out.String()), "gitdepo-gitdepo-git-o-3-direct")
		setShare(t, 4, "o-3-direct")
	})

	t.Run("azure", func(t *testing.T) {
		t.Cleanup(test.MockVariableValue(&setting.RepoStorage.Provider, "azure"))
		t.Cleanup(test.MockVariableValue(&setting.RepoStorage.Azure.ResourceGroup, "rg-git"))
		require.NoError(t, db.Insert(ctx, &repo_model.AzureStorageAccount{Name: "gdorg1abcd", OwnerID: 1}))
		require.NoError(t, db.Insert(ctx, &repo_model.AzureStorageShare{Share: "p-1", Account: "gdorg1abcd", Ready: true}))
		require.NoError(t, db.Insert(ctx, &repo_model.AzureStorageShare{Share: "p-2", Account: "gdpool", Ready: false}))
		var out strings.Builder
		require.NoError(t, PVManifests(ctx, &out, PVOptions{}))
		assert.Contains(t, out.String(), "# p-2: not ready in Azure yet")
		pvs := decodePVs(t, out.String())
		require.Len(t, pvs, 1)
		csi := pvs["gitdepo-gitdepo-git-p-1"]["spec"].(map[string]any)["csi"].(map[string]any)
		assert.Equal(t, "file.csi.azure.com", csi["driver"])
		assert.Equal(t, map[string]any{"resourceGroup": "rg-git", "storageAccount": "gdorg1abcd", "shareName": "p-1", "protocol": "nfs"},
			csi["volumeAttributes"])
	})
}
