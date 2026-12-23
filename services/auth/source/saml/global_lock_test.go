// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package saml

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"forgejo.org/modules/cache"
	"forgejo.org/modules/globallock/globallocktest"

	"github.com/stretchr/testify/require"
)

// An assertion ID that another instance is checking at the same moment is refused here: two instances sharing a
// cache can't both accept it.
func TestUseOnceAcrossInstances(t *testing.T) {
	require.NoError(t, cache.Init())
	for _, backend := range globallocktest.Backends() {
		t.Run(backend, func(t *testing.T) {
			id := "assertion-" + backend + "-" + time.Now().Format(time.RFC3339Nano)
			sum := sha256.Sum256([]byte(id))
			release := globallocktest.Hold(t, globallocktest.Instances(t, backend), "saml_assertion_4_"+hex.EncodeToString(sum[:]))
			require.ErrorContains(t, useOnce("assertion", 4, id, time.Minute), "used before")

			release()
			require.NoError(t, useOnce("assertion", 4, id, time.Minute))
			require.ErrorContains(t, useOnce("assertion", 4, id, time.Minute), "used before")
		})
	}
}
