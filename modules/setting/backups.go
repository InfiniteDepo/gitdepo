// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Backups is the configuration of the per-repository bundle exports ([backups]): a full bundle every FULL_INTERVAL
// and an incremental one every INCREMENTAL_INTERVAL in between, kept RETENTION_WEEKS weeks.
var Backups = struct {
	Enabled             bool
	IncrementalInterval time.Duration
	FullInterval        time.Duration
	RetentionWeeks      int
	Storage             *Storage
	OffCluster          OffClusterBackups
	// ProjectSnapshots takes a snapshot of every project's share every ProjectSnapshotInterval, kept
	// ProjectSnapshotRetentionDays days; only with a provider that takes snapshots (Azure Files).
	ProjectSnapshots             bool
	ProjectSnapshotInterval      time.Duration
	ProjectSnapshotRetentionDays int
	// ProjectSnapshotWritePause is how long a scheduled snapshot waits to pause the writes of every repository of the
	// project (their write locks, exclusively) so they are at one consistent point; 0 takes crash-consistent
	// snapshots. ProjectSnapshotWritePauseMaxHold is the longest the writes stay paused.
	ProjectSnapshotWritePause        time.Duration
	ProjectSnapshotWritePauseMaxHold time.Duration
}{
	ProjectSnapshotWritePauseMaxHold: 30 * time.Second,
	ProjectSnapshotInterval:          24 * time.Hour,
	ProjectSnapshotRetentionDays:     14,
	IncrementalInterval:              24 * time.Hour,
	FullInterval:                     7 * 24 * time.Hour,
	RetentionWeeks:                   4,
}

// MaxProjectSnapshots is the most scheduled snapshots a project's share keeps: Azure allows 200 per share, the rest
// is left to the operator.
const MaxProjectSnapshots = 180

func loadBackupsFrom(rootCfg ConfigProvider) (err error) {
	sec, _ := rootCfg.GetSection("backups")
	if sec != nil {
		Backups.Enabled = sec.Key("ENABLED").MustBool(false)
		if Backups.IncrementalInterval, err = sec.Key("INCREMENTAL_INTERVAL").MustDuration(24 * time.Hour); err != nil {
			return fmt.Errorf("[backups] INCREMENTAL_INTERVAL: %w", err)
		}
		if Backups.FullInterval, err = sec.Key("FULL_INTERVAL").MustDuration(7 * 24 * time.Hour); err != nil {
			return fmt.Errorf("[backups] FULL_INTERVAL: %w", err)
		}
		Backups.RetentionWeeks = sec.Key("RETENTION_WEEKS").MustInt(4)
		if Backups.IncrementalInterval <= 0 || Backups.FullInterval < Backups.IncrementalInterval {
			return errors.New("[backups] needs 0 < INCREMENTAL_INTERVAL <= FULL_INTERVAL")
		}
		if Backups.RetentionWeeks < 1 {
			return errors.New("[backups] RETENTION_WEEKS must be at least 1")
		}
		Backups.ProjectSnapshots = sec.Key("PROJECT_SNAPSHOTS").MustBool(false)
		if Backups.ProjectSnapshotInterval, err = sec.Key("PROJECT_SNAPSHOT_INTERVAL").MustDuration(24 * time.Hour); err != nil {
			return fmt.Errorf("[backups] PROJECT_SNAPSHOT_INTERVAL: %w", err)
		}
		Backups.ProjectSnapshotRetentionDays = sec.Key("PROJECT_SNAPSHOT_RETENTION_DAYS").MustInt(14)
		if Backups.ProjectSnapshotInterval < time.Hour || Backups.ProjectSnapshotRetentionDays < 1 {
			return errors.New("[backups] needs PROJECT_SNAPSHOT_INTERVAL of an hour or more and PROJECT_SNAPSHOT_RETENTION_DAYS of 1 or more")
		}
		if Backups.ProjectSnapshotWritePause, err = sec.Key("PROJECT_SNAPSHOT_WRITE_PAUSE").MustDuration(0); err != nil {
			return fmt.Errorf("[backups] PROJECT_SNAPSHOT_WRITE_PAUSE: %w", err)
		}
		if Backups.ProjectSnapshotWritePauseMaxHold, err = sec.Key("PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD").MustDuration(30 * time.Second); err != nil {
			return fmt.Errorf("[backups] PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD: %w", err)
		}
		// pushes wait for the pause (and are refused after [repository] STORAGE_MOVE_LOCK_TIMEOUT): keep it short
		if Backups.ProjectSnapshotWritePause < 0 || Backups.ProjectSnapshotWritePause > time.Minute ||
			Backups.ProjectSnapshotWritePauseMaxHold <= 0 || Backups.ProjectSnapshotWritePauseMaxHold > 5*time.Minute {
			return errors.New("[backups] needs PROJECT_SNAPSHOT_WRITE_PAUSE between 0 and 1m and PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD above 0 and at most 5m")
		}
		if Backups.ProjectSnapshotWritePause > 0 && Backups.ProjectSnapshotWritePause+Backups.ProjectSnapshotWritePauseMaxHold >= RepoStorage.MoveLockTimeout {
			return fmt.Errorf("[backups] PROJECT_SNAPSHOT_WRITE_PAUSE + PROJECT_SNAPSHOT_WRITE_PAUSE_MAX_HOLD must be shorter than [repository] STORAGE_MOVE_LOCK_TIMEOUT (%v), or pushes are refused during a pause", RepoStorage.MoveLockTimeout)
		}
		// Azure keeps at most 200 snapshots per share; leave room for the operator's own
		if kept := time.Duration(Backups.ProjectSnapshotRetentionDays) * 24 * time.Hour / Backups.ProjectSnapshotInterval; kept > MaxProjectSnapshots {
			return fmt.Errorf("[backups] PROJECT_SNAPSHOT_RETENTION_DAYS / PROJECT_SNAPSHOT_INTERVAL keeps %d snapshots per project, more than %d", kept, MaxProjectSnapshots)
		}
	}
	if Backups.Storage, err = getStorage(rootCfg, "backups", "", sec); err != nil {
		return err
	}
	if err := loadOffClusterBackupsFrom(rootCfg); err != nil {
		return err
	}
	return loadBackupProfilesFrom(rootCfg)
}

// OffClusterBackups is the opt-in copy of every bundle to a separate Azure Blob storage account
// ([backups_offcluster], storage in [storage.backups_offcluster]), kept RETENTION_WEEKS weeks and never deleted before
// the blob's immutability policy expires.
type OffClusterBackups struct {
	Enabled        bool
	RetentionWeeks int
	// AllowMutable lets the copy start on a container without version-level immutability (a warning instead of a
	// refusal), for test servers such as Azurite.
	AllowMutable bool
	Storage      *Storage
}

func loadOffClusterBackupsFrom(rootCfg ConfigProvider) (err error) {
	c := &Backups.OffCluster
	sec, _ := rootCfg.GetSection("backups_offcluster")
	if sec == nil || !sec.Key("ENABLED").MustBool(false) {
		*c = OffClusterBackups{}
		return nil
	}
	if !Backups.Enabled {
		return errors.New("[backups_offcluster] needs [backups] ENABLED")
	}
	c.Enabled = true
	c.AllowMutable = sec.Key("ALLOW_MUTABLE_CONTAINER").MustBool(false)
	if c.RetentionWeeks = sec.Key("RETENTION_WEEKS").MustInt(13); c.RetentionWeeks < 1 {
		return errors.New("[backups_offcluster] RETENTION_WEEKS must be at least 1")
	}
	if c.Storage, err = getStorage(rootCfg, "backups_offcluster", "", sec); err != nil {
		return err
	}
	return checkOffClusterStorage(c.Storage, Backups.Storage)
}

// endpointAccount names the storage account of an endpoint: host, port (the scheme's default if none) and path, which
// holds the account on path-style endpoints such as Azurite's.
func endpointAccount(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return strings.ToLower(endpoint)
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[strings.ToLower(u.Scheme)]
	}
	return strings.ToLower(u.Hostname() + ":" + port + "/" + strings.Trim(u.Path, "/"))
}

// Place names where an Azure Blob or S3 storage keeps its objects, however its endpoint is written: the type, the
// account (endpointAccount) and the container or bucket. It is empty for local storage.
func (storage *Storage) Place() string {
	switch storage.Type {
	case AzureBlobStorageType:
		return "azureblob\x00" + endpointAccount(storage.AzureBlobConfig.Endpoint) + "\x00" + storage.AzureBlobConfig.Container
	case MinioStorageType:
		endpoint := storage.MinioConfig.Endpoint // host[:port]
		if !strings.Contains(endpoint, "://") {
			scheme := "http://"
			if storage.MinioConfig.UseSSL {
				scheme = "https://"
			}
			endpoint = scheme + endpoint
		}
		return "minio\x00" + endpointAccount(endpoint) + "\x00" + storage.MinioConfig.Bucket
	}
	return ""
}

// checkOffClusterStorage refuses an off-cluster store that isn't Azure Blob, that would sign in with a stored secret
// (an account key or a SAS token in the endpoint: only the default Azure credential, such as workload identity, is
// allowed), or that is the storage account of the local bundles.
func checkOffClusterStorage(s, local *Storage) error {
	if s.Type != AzureBlobStorageType {
		return fmt.Errorf("[storage.backups_offcluster] STORAGE_TYPE must be %s, not %q", AzureBlobStorageType, s.Type)
	}
	cfg := s.AzureBlobConfig
	if cfg.AccountKey != "" {
		return errors.New("[storage.backups_offcluster] must not use AZURE_BLOB_ACCOUNT_KEY (also inherited from [storage]): it signs in with the default Azure credential, such as workload identity")
	}
	if strings.ContainsAny(cfg.Endpoint, "?#") {
		return errors.New("[storage.backups_offcluster] AZURE_BLOB_ENDPOINT must not carry a query (a SAS token): it signs in with the default Azure credential, such as workload identity")
	}
	if local != nil && local.Type == AzureBlobStorageType && endpointAccount(local.AzureBlobConfig.Endpoint) == endpointAccount(cfg.Endpoint) {
		return errors.New("[storage.backups_offcluster] must be another storage account than the [backups] storage")
	}
	return nil
}
