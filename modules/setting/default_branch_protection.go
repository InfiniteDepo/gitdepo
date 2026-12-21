// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

// The modes of the default branch protection of new repositories. An organization stores one of them as its own
// override; an empty value there means the site setting.
const (
	DefaultBranchProtectionOn  = "on"
	DefaultBranchProtectionOff = "off"
)

// DefaultBranchProtectionState is stored as JSON in the "repository.default_branch_protection" system setting. An empty
// Mode means the app.ini default ([repository] DEFAULT_BRANCH_PROTECTION, on unless set), so a new install protects;
// the migration that added the setting stored "off" for the installs that existed then.
type DefaultBranchProtectionState struct {
	Mode string `json:"mode"`
	// OrgOwnersCanRelax lets organization owners relax the protection in their organization's repositories (site
	// admins always can).
	OrgOwnersCanRelax bool  `json:"org_owners_can_relax"`
	UpdatedBy         int64 `json:"updated_by"`
	UpdatedUnix       int64 `json:"updated_unix"`
}

// Enabled reports whether new repositories get the protection: the stored mode, else the app.ini default. Only an
// explicit "off" turns it off, so a broken value protects.
func (s DefaultBranchProtectionState) Enabled() bool {
	if s.Mode == "" {
		return Repository.DefaultBranchProtection
	}
	return s.Mode != DefaultBranchProtectionOff
}
