// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package externalsecret

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The default client follows the host policy (webhook ALLOWED_HOST_LIST, default external): a store at an internal
// address is refused at the connection.
func TestDoRefusesInternalAddress(t *testing.T) {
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
}
