// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package swagger

import (
	api "forgejo.org/modules/structs"
)

// BackupPolicy
// swagger:response BackupPolicy
type swaggerResponseBackupPolicy struct {
	// in:body
	Body api.BackupPolicy `json:"body"`
}

// BackupPolicyList
// swagger:response BackupPolicyList
type swaggerResponseBackupPolicyList struct {
	// in:body
	Body []api.BackupPolicy `json:"body"`
}

// BackupRunList
// swagger:response BackupRunList
type swaggerResponseBackupRunList struct {
	// in:body
	Body []api.BackupRun `json:"body"`
}
