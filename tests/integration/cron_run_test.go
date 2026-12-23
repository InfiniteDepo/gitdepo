// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"context"
	"errors"
	"net/http"
	"testing"

	auth_model "forgejo.org/models/auth"
	"forgejo.org/modules/globallock"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type unreachableLocker struct{ globallock.Locker }

func (unreachableLocker) TryLock(ctx context.Context, _ string) (bool, context.Context, globallock.ReleaseFunc, error) {
	return false, ctx, func() {}, errors.New("lock service unreachable")
}

// A run by hand that doesn't start tells the admin why: the task runs (on this or another instance), or the lock
// service failed.
func TestCronRunNotStarted(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	session := loginUser(t, "user1")
	token := getTokenForLoggedInUser(t, session, auth_model.AccessTokenScopeWriteAdmin)
	runAPI := func(status int) {
		t.Helper()
		MakeRequest(t, NewRequest(t, "POST", "/api/v1/admin/cron/archive_cleanup").AddTokenAuth(token), status)
	}
	runWeb := func() string {
		t.Helper()
		session.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin", map[string]string{"op": "archive_cleanup"}), http.StatusSeeOther)
		return flashText(t, session)
	}

	t.Run("Busy", func(t *testing.T) {
		_, release, err := globallock.DefaultLocker().Lock(t.Context(), "cron_archive_cleanup") // another instance runs it
		require.NoError(t, err)
		defer release()
		runAPI(http.StatusConflict)
		flash := runWeb()
		assert.Contains(t, flash, "warning=")
		assert.Contains(t, flash, "is already running")
	})

	t.Run("LockServiceDown", func(t *testing.T) {
		var down globallock.Locker = unreachableLocker{}
		globallock.Override.Store(&down)
		defer globallock.Override.Store(nil)
		runAPI(http.StatusServiceUnavailable)
		flash := runWeb()
		assert.Contains(t, flash, "error=")
		assert.Contains(t, flash, "could not be started")
	})

	runAPI(http.StatusNoContent)
	flash := runWeb()
	assert.Contains(t, flash, "success=")
}
