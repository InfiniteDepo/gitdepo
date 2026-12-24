// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"errors"
	"fmt"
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
}{
	IncrementalInterval: 24 * time.Hour,
	FullInterval:        7 * 24 * time.Hour,
	RetentionWeeks:      4,
}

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
	}
	Backups.Storage, err = getStorage(rootCfg, "backups", "", sec)
	return err
}
