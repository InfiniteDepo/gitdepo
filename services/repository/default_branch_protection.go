// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repository

import (
	"context"
	"time"

	system_model "forgejo.org/models/system"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/json"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/setting/config"
)

// SetDefaultBranchProtection stores the site setting of the default branch protection of new repositories; the
// change is recorded in the audit log by SetSettings.
func SetDefaultBranchProtection(ctx context.Context, doer *user_model.User, enabled, orgOwnersCanRelax bool) error {
	mode := setting.DefaultBranchProtectionOff
	if enabled {
		mode = setting.DefaultBranchProtectionOn
	}
	v, err := json.Marshal(setting.DefaultBranchProtectionState{
		Mode: mode, OrgOwnersCanRelax: orgOwnersCanRelax, UpdatedBy: doer.ID, UpdatedUnix: time.Now().Unix(),
	})
	if err != nil {
		return err
	}
	if err := system_model.SetSettings(ctx, map[string]string{setting.Config().DefaultBranchProtection.DynKey(): string(v)}); err != nil {
		return err
	}
	if g := config.GetDynGetter(); g != nil {
		g.InvalidateCache()
	}
	return nil
}
