// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package externalsecret

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The default client follows its own host policy ([actions] SECRET_STORE_ALLOWED_HOST_LIST, default external), read
// at use: a store at an internal address is refused at the connection, whatever the webhook policy allows.
func TestDoRefusesInternalAddress(t *testing.T) {
	defer test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback")()
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()
	require.Nil(t, Transport)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	require.NoError(t, err)
	_, _, err = do(req)
	require.Error(t, err)
	assert.Equal(t, ReasonBlocked, Reason(err))
	assert.False(t, called)

	defer test.MockVariableValue(&setting.Actions.SecretStoreAllowedHostList, "loopback")()
	status, _, err := do(req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, status)
	assert.True(t, called, "the store's own list allows it")
}
