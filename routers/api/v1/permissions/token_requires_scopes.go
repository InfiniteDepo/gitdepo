// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package permissions

import (
	"fmt"
	"net/http"

	auth_model "forgejo.org/models/auth"
)

func TokenRequiresScopes(ctx Context, requiredScopeCategories []auth_model.AccessTokenScopeCategory, requiredScopeLevel auth_model.AccessTokenScopeLevel) {
	TokenRequiresScopesOrFine(ctx, requiredScopeCategories, requiredScopeLevel, "", "")
}

// TokenRequiresScopesOrFine is TokenRequiresScopes where the fine-grained scope fine (see FineScopeForRoute), if not
// empty, also satisfies the requirement of its own category. The token must hold the scope also, if not empty, as
// well (see AlsoRequiredScopeForRoute).
func TokenRequiresScopesOrFine(ctx Context, requiredScopeCategories []auth_model.AccessTokenScopeCategory, requiredScopeLevel auth_model.AccessTokenScopeLevel, fine, also auth_model.AccessTokenScope) {
	// no scope required
	if len(requiredScopeCategories) == 0 {
		return
	}

	// Need OAuth2 token to be present.
	hasScope, scope := ctx.Authentication().Scope().Get()
	if !hasScope {
		return
	}

	// get the required scope for the given access level and category
	requiredScopes := auth_model.GetRequiredScopes(requiredScopeLevel, requiredScopeCategories...)
	allow, err := ScopeAllows(scope, requiredScopeCategories, requiredScopeLevel, fine)
	if err != nil {
		ctx.Error(http.StatusForbidden, "tokenRequiresScope", "checking scope failed: "+err.Error())
		return
	}

	if !allow {
		ctx.Error(http.StatusForbidden, "tokenRequiresScope", fmt.Sprintf("token does not have at least one of required scope(s): %v", requiredScopes))
		return
	}

	if also != "" {
		if allow, err := scope.HasScope(also); err != nil || !allow {
			ctx.Error(http.StatusForbidden, "tokenRequiresScope", fmt.Sprintf("token does not have the required scope: %s", also))
			return
		}
	}

	ctx.SetRequiredScopeCategories(requiredScopeCategories)
}

// ScopeAllows reports whether scope holds the scope of every category at level, where the fine-grained scope fine,
// if not empty, may stand in for the scope of its own category. A fine scope only ever replaces a category scope
// that implies it at the same level, so it can't widen what the category scope grants.
func ScopeAllows(scope auth_model.AccessTokenScope, categories []auth_model.AccessTokenScopeCategory, level auth_model.AccessTokenScopeLevel, fine auth_model.AccessTokenScope) (bool, error) {
	fineCategory, isFine := auth_model.FineScopeCategory(fine)
	if fine != "" && !isFine {
		return false, fmt.Errorf("invalid fine-grained scope: %s", fine)
	}
	for _, category := range categories {
		allow, err := scope.HasScope(auth_model.GetRequiredScopes(level, category)...)
		if err != nil {
			return false, err
		}
		if !allow && isFine && category == fineCategory && (level == auth_model.Read || auth_model.FineScopeLevel(fine) >= auth_model.Write) {
			if allow, err = scope.HasScope(fine); err != nil {
				return false, err
			}
		}
		if !allow {
			return false, nil
		}
	}
	return true, nil
}
