// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// BackupProfiles are the storage targets of backup policies, by name: [backup.profile.<name>] sections with
// STORAGE_TYPE minio or azureblob and the keys of that storage type. A profile is read from its own section only,
// never from [storage] or [storage.<type>], and one that names a storage of the instance itself is refused
// (checkBackupProfiles), so it can't end up in the primary storage account.
var BackupProfiles = map[string]*Storage{}

const backupProfilePrefix = "backup.profile."

var backupProfileName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func loadBackupProfilesFrom(rootCfg ConfigProvider) error {
	BackupProfiles = map[string]*Storage{}
	for _, sec := range rootCfg.Sections() {
		name := sec.Name()
		if name == "backup" || name == "backup.profile" {
			// go-ini lets [backup.profile.<name>] read every key of these sections
			if len(sec.Keys()) > 0 {
				return fmt.Errorf("[%s] must have no keys: every backup profile would inherit them", name)
			}
			continue
		}
		profile, ok := strings.CutPrefix(name, backupProfilePrefix)
		if !ok {
			continue
		}
		if !backupProfileName.MatchString(profile) {
			return fmt.Errorf("[%s]: a profile name is lowercase letters, digits, - and _", name)
		}
		typ := ConfigSectionKeyString(sec, "STORAGE_TYPE")
		if typ != string(MinioStorageType) && typ != string(AzureBlobStorageType) {
			return fmt.Errorf("[%s] STORAGE_TYPE must be %s or %s", name, MinioStorageType, AzureBlobStorageType)
		}
		s := &Storage{Type: StorageType(typ)}
		var err error
		if s.Type == MinioStorageType {
			err = sec.MapTo(&s.MinioConfig)
			if err == nil && (s.MinioConfig.Endpoint == "" || s.MinioConfig.Bucket == "") {
				err = errors.New("MINIO_ENDPOINT and MINIO_BUCKET are required")
			}
		} else {
			err = sec.MapTo(&s.AzureBlobConfig)
			if err == nil && (s.AzureBlobConfig.Endpoint == "" || s.AzureBlobConfig.Container == "") {
				err = errors.New("AZURE_BLOB_ENDPOINT and AZURE_BLOB_CONTAINER are required")
			}
		}
		if err != nil {
			return fmt.Errorf("[%s]: %w", name, err)
		}
		BackupProfiles[profile] = s
	}
	return nil
}

// BackupProfileInstanceStorage names the section of a storage of the instance itself (its files, the [backups]
// bundles or their off-cluster copy) that keeps its objects where the profile does: the same account and container
// or bucket, whatever the base path. It is empty for a profile of its own.
func BackupProfileInstanceStorage(profile *Storage) string {
	for _, s := range []struct {
		section string
		storage *Storage
	}{
		{"attachment", Attachment.Storage},
		{"lfs", LFS.Storage},
		{"avatar", Avatar.Storage},
		{"repo-avatar", RepoAvatar.Storage},
		{"repo-archive", RepoArchive.Storage},
		{"packages", Packages.Storage},
		{"storage.actions_log", Actions.LogStorage},
		{"actions.artifacts", Actions.ArtifactStorage},
		{"backups", Backups.Storage},
		{"backups_offcluster", Backups.OffCluster.Storage},
	} {
		if s.storage != nil && s.storage.Place() != "" && s.storage.Place() == profile.Place() {
			return s.section
		}
	}
	return ""
}

// checkBackupProfiles refuses a profile on a storage of the instance itself, once every storage is loaded.
func checkBackupProfiles() error {
	for _, name := range slices.Sorted(maps.Keys(BackupProfiles)) {
		if section := BackupProfileInstanceStorage(BackupProfiles[name]); section != "" {
			return fmt.Errorf("[%s%s] is the storage of [%s]: a backup profile needs a container or bucket of its own, better in another account", backupProfilePrefix, name, section)
		}
	}
	return nil
}
