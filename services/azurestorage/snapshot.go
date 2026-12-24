// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package azurestorage

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/repostorage"
	"forgejo.org/modules/setting"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/storage/armstorage"
)

// snapshotTimeLayout is how Azure writes a snapshot's time, and how a request names it (x-ms-snapshot).
const snapshotTimeLayout = "2006-01-02T15:04:05.0000000Z"

// snapshotDirLayout is the name of a snapshot's directory in SNAPSHOT_DIR of a mounted NFS share.
const snapshotDirLayout = "@GMT-2006.01.02-15.04.05"

// shareInAzure is the account and Azure name of a ready share.
func shareInAzure(ctx context.Context, share string) (account, name string, err error) {
	row, err := repo_model.GetAzureStorageShare(ctx, share)
	if err != nil {
		return "", "", err
	}
	if row == nil || !row.Ready {
		return "", "", repostorage.ErrShareNotReady{Share: share}
	}
	acc, err := repo_model.GetAzureStorageAccount(ctx, row.Account)
	if err != nil {
		return "", "", err
	}
	return row.Account, azureShareName(acc != nil, share), nil
}

// CreateSnapshot takes a share snapshot (PUT on the share with $expand=snapshots).
func (provider) CreateSnapshot(ctx context.Context, share string) (repostorage.Snapshot, error) {
	account, name, err := shareInAzure(ctx, share)
	if err != nil {
		return repostorage.Snapshot{}, err
	}
	c, err := getClient()
	if err != nil {
		return repostorage.Snapshot{}, err
	}
	resp, err := c.shares.Create(ctx, c.cfg.ResourceGroup, account, name, armstorage.FileShare{}, &armstorage.FileSharesClientCreateOptions{Expand: new("snapshots")})
	if err != nil {
		return repostorage.Snapshot{}, fmt.Errorf("snapshot of share %s in %s: %w", name, account, err)
	}
	if resp.FileShareProperties == nil || resp.FileShareProperties.SnapshotTime == nil {
		return repostorage.Snapshot{}, errors.New("azure answered a snapshot without its time")
	}
	t := resp.FileShareProperties.SnapshotTime.UTC()
	return repostorage.Snapshot{ID: t.Format(snapshotTimeLayout), Created: t}, nil
}

// ListSnapshots lists the share's snapshots.
func (provider) ListSnapshots(ctx context.Context, share string) ([]repostorage.Snapshot, error) {
	account, name, err := shareInAzure(ctx, share)
	if repostorage.IsErrShareNotReady(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	c, err := getClient()
	if err != nil {
		return nil, err
	}
	var out []repostorage.Snapshot
	pager := c.shares.NewListPager(c.cfg.ResourceGroup, account, &armstorage.FileSharesClientListOptions{Expand: new("snapshots"), Filter: new(name)})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, it := range page.Value {
			if it.Name == nil || *it.Name != name || it.Properties == nil || it.Properties.SnapshotTime == nil {
				continue // another share with this prefix, or the share itself
			}
			t := it.Properties.SnapshotTime.UTC()
			out = append(out, repostorage.Snapshot{ID: t.Format(snapshotTimeLayout), Created: t})
		}
	}
	return out, nil
}

// DeleteSnapshot deletes one snapshot of the share; one that is gone is no error.
func (provider) DeleteSnapshot(ctx context.Context, share, id string) error {
	if _, err := time.Parse(snapshotTimeLayout, id); err != nil {
		return fmt.Errorf("invalid snapshot %q", id) // never send a DELETE without a valid snapshot: it would be the share's
	}
	account, name, err := shareInAzure(ctx, share)
	if err != nil {
		return err
	}
	c, err := getClient()
	if err != nil {
		return err
	}
	if _, err := c.shares.Delete(ctx, c.cfg.ResourceGroup, account, name, &armstorage.FileSharesClientDeleteOptions{XMSSnapshot: new(id)}); err != nil && !isNotFound(err) {
		return fmt.Errorf("delete snapshot %s of share %s in %s: %w", id, name, account, err)
	}
	return nil
}

// SnapshotPath is <share>/<SNAPSHOT_DIR>/@GMT-<time>, where an NFS mount shows the share's snapshots.
func (provider) SnapshotPath(share, id string) string {
	t, err := time.Parse(snapshotTimeLayout, id)
	if err != nil {
		return repostorage.InvalidPath()
	}
	return filepath.Join(repostorage.SharePath(share), filepath.FromSlash(setting.RepoStorage.Azure.SnapshotDir), t.Format(snapshotDirLayout))
}
