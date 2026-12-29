// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package repo

import (
	stdctx "context"
	"errors"
	"net/http"
	"testing"

	"forgejo.org/services/contexttest"

	"github.com/stretchr/testify/assert"
)

func TestHistoryError(t *testing.T) {
	// once the git context expired, git is killed and later calls fail with errors that don't say why
	killed := errors.New("write |1: file already closed")
	expired, cancel := stdctx.WithTimeout(stdctx.Background(), 0)
	defer cancel()

	ctx, resp := contexttest.MockAPIContext(t, "user2/repo1/file-contents")
	historyError(ctx, expired, "GetTreeEntryByPath", killed)
	assert.Equal(t, http.StatusServiceUnavailable, resp.Code)
	assert.Equal(t, "60", resp.Header().Get("Retry-After"))

	ctx, resp = contexttest.MockAPIContext(t, "user2/repo1/file-contents")
	historyError(ctx, stdctx.Background(), "GetTreeEntryByPath", killed)
	assert.Equal(t, http.StatusInternalServerError, resp.Code)
	assert.Empty(t, resp.Header().Get("Retry-After"))
}
