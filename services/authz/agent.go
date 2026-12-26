// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package authz

import (
	auth_model "forgejo.org/models/auth"
	"forgejo.org/modules/setting"
)

// OwnedTokenExpiryPolicy is the expiry policy of a token of an organization, a project or a repository: the
// instance's access token policy, and for an agent (#482) also a required expiry of at most
// auth_model.AgentMaxLifetimeDays, whatever the instance allows.
func OwnedTokenExpiryPolicy(isAgent bool) setting.CredentialExpiryPolicy {
	p := setting.AccessTokenExpiry
	if isAgent {
		p.Required = true
		if p.MaxLifetimeDays <= 0 || p.MaxLifetimeDays > auth_model.AgentMaxLifetimeDays {
			p.MaxLifetimeDays = auth_model.AgentMaxLifetimeDays
		}
	}
	return p
}
