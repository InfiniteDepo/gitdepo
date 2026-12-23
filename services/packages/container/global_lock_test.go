// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package container

import (
	"context"
	"testing"
	"time"

	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/globallock/globallocktest"
	packages_service "forgejo.org/services/packages"

	"github.com/stretchr/testify/require"
)

// The first upload of an image creates its package on one instance at a time: an upload waits while another instance
// creates it, and then finds the package that one made.
func TestGetOrCreateUploadVersionAcrossInstances(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	owner := unittest.AssertExistsAndLoadBean(t, &user_model.User{ID: 2})
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			pi := &packages_service.PackageInfo{Owner: owner, Name: "Lock-" + backend}
			release := globallocktest.Hold(t, globallocktest.Instances(t, backend), "container_upload_2_lock-"+backend)
			ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
			defer cancel()
			_, err := GetOrCreateUploadVersion(ctx, pi)
			require.ErrorIs(t, err, context.DeadlineExceeded)

			release()
			first, err := GetOrCreateUploadVersion(t.Context(), pi)
			require.NoError(t, err)
			again, err := GetOrCreateUploadVersion(t.Context(), pi)
			require.NoError(t, err)
			require.Equal(t, first.ID, again.ID)
		})
	}
}
