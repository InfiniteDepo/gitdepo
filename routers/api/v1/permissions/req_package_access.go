// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package permissions

import (
	"net/http"

	"forgejo.org/models/perm"
	packages_service "forgejo.org/services/packages"
)

// ReqPackageAccess requires accessMode on the package, from a credential whose repository limit allows it (see
// packages_service.RepoLimit, the rule of the package registries); a limited credential has no site admin's access.
func ReqPackageAccess(ctx Context, accessMode perm.AccessMode) {
	limit := packages_service.CredentialRepoLimit(ctx.Authentication())
	switch {
	case limit == packages_service.RepoLimitNoAccess:
		ctx.Error(http.StatusForbidden, "reqPackageAccess", "token is limited to selected repositories")
		return
	case limit == packages_service.RepoLimitPublicOnly && (accessMode > perm.AccessModeRead || !ctx.PackageOwner().Visibility.IsPublic()):
		ctx.Error(http.StatusForbidden, "reqPackageAccess", "token scope is limited to reading public packages")
		return
	}
	if ctx.PackageAccessMode() < accessMode && (limit != packages_service.RepoLimitNone || !IsUserSiteAdmin(ctx)) {
		ctx.Error(http.StatusForbidden, "reqPackageAccess", "user should have specific permission or be a site admin")
		return
	}
}
