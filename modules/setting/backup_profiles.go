// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"fmt"
	"regexp"
	"strings"
)

// BackupProfiles are the storage targets of backup policies, by name: [backup.profile.<name>] sections with
// STORAGE_TYPE minio or azureblob and the keys of that storage type (or a [storage.<type>] section), read like every
// other storage.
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
		s, err := getStorage(rootCfg, "backup_profile_"+profile, "", sec)
		if err != nil {
			return fmt.Errorf("[%s]: %w", name, err)
		}
		BackupProfiles[profile] = s
	}
	return nil
}
