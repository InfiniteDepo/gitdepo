// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpods

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/gitpod"
	"forgejo.org/modules/setting"
	"forgejo.org/services/azurestorage"

	"go.yaml.in/yaml/v3"
)

// PVOptions says where the shares of the local provider are: an NFS export with a directory per share. The Azure
// provider needs none, every share's account is in the database.
type PVOptions struct {
	NFSServer, NFSPath string
}

// nfsMountOptions are those of the example StorageClasses, with every one the mount check requires
// (docs/storage-layout.md#git-on-nfs).
var nfsMountOptions = []string{"nfsvers=4.1", "hard", "lookupcache=positive", "nconnect=4", "noresvport", "sec=sys"}

// PVManifests writes the PersistentVolume of every share of a kind in SHARE_KINDS that has a PVC, and of every share of
// another kind that holds data and has a git_pod_share row (GitPodVolumeKept, or its state from before its kind was
// turned off), for [git_pods] PERSISTENT_VOLUMES, as YAML documents, for the operator to apply: gitdepo never creates cluster-scoped objects. It only reads the
// database. A share not ready in Azure yet is named in a comment and left out.
func PVManifests(ctx context.Context, w io.Writer, opts PVOptions) error {
	if gitpod.Namespace() == "" {
		return errors.New("[git_pods] NAMESPACE is needed outside the cluster")
	}
	azure := setting.RepoStorage.Provider == "azure"
	if !azure && (opts.NFSServer == "" || opts.NFSPath == "") {
		return errors.New("the local provider needs the NFS server and the exported path of the shares root")
	}
	// a share of a kind that is off keeps its PV while it has a row (volume_kept, or the state it had before the
	// controller saw the kind go): its PVC is kept, and a PV left out would be pruned
	_, volumes, inUse, err := wantedShares(ctx)
	if err != nil {
		return err
	}
	rows, err := repo_model.FindGitPodShares(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if slices.Contains(inUse, r.Share) {
			volumes = append(volumes, r.Share)
		}
	}
	slices.Sort(volumes)
	for _, share := range slices.Compact(volumes) {
		var csi map[string]any
		if azure {
			account, name, err := azurestorage.Location(ctx, share)
			if err != nil {
				return err
			}
			if account == "" {
				if _, err := fmt.Fprintf(w, "# %s: not ready in Azure yet\n", share); err != nil {
					return err
				}
				continue
			}
			rg := setting.RepoStorage.Azure.ResourceGroup
			csi = map[string]any{
				"driver":       "file.csi.azure.com",
				"volumeHandle": rg + "#" + account + "#" + name,
				"volumeAttributes": map[string]any{
					"resourceGroup": rg, "storageAccount": account, "shareName": name, "protocol": "nfs",
				},
			}
		} else {
			csi = map[string]any{
				"driver":           "nfs.csi.k8s.io",
				"volumeHandle":     opts.NFSServer + "#" + opts.NFSPath + "#" + share,
				"volumeAttributes": map[string]any{"server": opts.NFSServer, "share": opts.NFSPath, "subDir": share},
			}
		}
		pv := map[string]any{
			"apiVersion": "v1", "kind": "PersistentVolume",
			"metadata": map[string]any{"name": PVName(share), "labels": labels(share)},
			"spec": map[string]any{
				"capacity":                      map[string]any{"storage": setting.GitPods.StorageSize},
				"accessModes":                   []string{"ReadWriteMany"},
				"persistentVolumeReclaimPolicy": "Retain", // deleting the PVC never deletes a project's data
				"storageClassName":              "",
				"mountOptions":                  nfsMountOptions,
				// only the share's PVC can bind it
				"claimRef": map[string]any{"namespace": gitpod.Namespace(), "name": gitpod.ServiceName(share)},
				"csi":      csi,
			},
		}
		b, err := yaml.Marshal(pv)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "---\n%s", b); err != nil {
			return err
		}
	}
	return nil
}
