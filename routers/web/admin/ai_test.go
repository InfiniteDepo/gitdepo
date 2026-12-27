// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package admin

import (
	"fmt"
	"net/http"
	"testing"

	audit_model "forgejo.org/models/audit"
	system_model "forgejo.org/models/system"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/globallock/globallocktest"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/setting/config"
	ai_service "forgejo.org/services/ai"
	"forgejo.org/services/contexttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAIPageAndTestErrors(t *testing.T) {
	unittest.PrepareTestEnv(t)
	t.Cleanup(func() {
		require.NoError(t, system_model.SetSettings(t.Context(), map[string]string{setting.Config().AI.DynKey(): ""}))
		config.GetDynGetter().InvalidateCache()
	})
	s, err := ai_service.Save(audit_model.WithSystem(t.Context(), "test"), ai_service.Input{
		Chat: ai_service.ProviderInput{Type: new("openai"), BaseURL: new("https://llm.example/v1"), Model: new("m"), Key: new("sk-admin-unit-test-key")},
	})
	require.NoError(t, err)
	require.NotEmpty(t, s.Chat.KeyEnc)

	// the page data never holds the stored key, encrypted or not
	ctx, resp := contexttest.MockContext(t, "admin/ai")
	contexttest.LoadUser(t, ctx, 1)
	AI(ctx)
	assert.Equal(t, http.StatusOK, resp.Code)
	assert.NotContains(t, fmt.Sprint(ctx.Data), s.Chat.KeyEnc)

	// an error that is not about the request is not shown: it can name internal hosts
	globallocktest.FailLocks(t)
	ctx, resp = contexttest.MockContext(t, "admin/ai/test/chat")
	contexttest.LoadUser(t, ctx, 1)
	ctx.SetParams(":role", "chat")
	AITest(ctx)
	assert.Equal(t, http.StatusInternalServerError, resp.Code)
	assert.Empty(t, ctx.Flash.ErrorMsg)
	assert.NotContains(t, resp.Body.String(), globallocktest.ErrUnreachable.Error())
}
