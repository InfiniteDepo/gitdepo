// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migration

import "context"

type claimCheckKey struct{}

// WithClaimCheck gives the migration a check that fails once its run no longer owns the migration task (a retry took
// it over, or it was cancelled), for CheckClaim to call before the migration deletes anything on disk.
func WithClaimCheck(ctx context.Context, check func(context.Context) error) context.Context {
	return context.WithValue(ctx, claimCheckKey{}, check)
}

// CheckClaim runs the check of WithClaimCheck; without one (not a migration task) it passes.
func CheckClaim(ctx context.Context) error {
	if check, ok := ctx.Value(claimCheckKey{}).(func(context.Context) error); ok {
		return check(ctx)
	}
	return nil
}
