// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"net/http"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	system_model "forgejo.org/models/system"
	"forgejo.org/modules/setting"
	ai_service "forgejo.org/services/ai"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const aiAdminKey = "sk-ai-integration-key-0123456789"

func TestAdminAISettings(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	defer func() {
		require.NoError(t, system_model.SetSettings(db.DefaultContext, map[string]string{setting.Config().AI.DynKey(): ""}))
		bumpSettingsRevision(t)
	}()
	bumpSettingsRevision(t)

	// off until an admin configures it
	assert.False(t, ai_service.LoadFresh(t.Context()).Enabled)

	user2 := loginUser(t, "user2")
	user2.MakeRequest(t, NewRequest(t, "GET", "/admin/ai"), http.StatusForbidden)
	user2.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/ai", map[string]string{"enabled": "on"}), http.StatusForbidden)
	user2.MakeRequest(t, NewRequest(t, "POST", "/admin/ai/test/chat"), http.StatusForbidden)
	MakeRequest(t, NewRequest(t, "GET", "/admin/ai"), http.StatusSeeOther)

	admin := loginUser(t, "user1")
	page := admin.MakeRequest(t, NewRequest(t, "GET", "/admin/ai"), http.StatusOK).Body.String()
	assert.Contains(t, page, `id="ai-form"`)
	assert.NotContains(t, page, `id="ai-test-chat"`, "no test button without a provider")

	var before int64
	_, err := db.GetEngine(t.Context()).Table("audit_event").Select("COALESCE(MAX(id), 0)").Get(&before)
	require.NoError(t, err)

	// turning on without the acknowledgement is refused, and nothing is stored
	form := map[string]string{
		"chat_type": "fake", "chat_base_url": "https://fake.invalid", "chat_model": "fake-model", "chat_key": aiAdminKey,
		"enabled": "on",
	}
	resp := admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/ai", form), http.StatusSeeOther)
	assert.Equal(t, "/admin/ai", resp.Header().Get("Location"))
	bumpSettingsRevision(t)
	assert.False(t, ai_service.LoadFresh(t.Context()).Chat.Configured())

	form["retention_acknowledged"] = "on"
	admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/ai", form), http.StatusSeeOther)
	bumpSettingsRevision(t)
	s := ai_service.LoadFresh(t.Context())
	assert.True(t, s.Enabled)
	assert.Equal(t, "fake-model", s.Chat.Model)
	assert.NotEmpty(t, s.Chat.KeyEnc)

	page = admin.MakeRequest(t, NewRequest(t, "GET", "/admin/ai"), http.StatusOK).Body.String()
	assert.NotContains(t, page, aiAdminKey)
	assert.NotContains(t, page, s.Chat.KeyEnc)
	assert.Contains(t, page, `id="ai-test-chat"`)

	var es []*audit_model.Entry
	require.NoError(t, db.GetEngine(t.Context()).Where("id > ? AND action = ?", before, "admin.ai.settings_changed").Find(&es))
	require.Len(t, es, 1)
	assert.Equal(t, int64(1), es[0].ActorID)
	assert.NotContains(t, es[0].Data, aiAdminKey)
	assert.Contains(t, es[0].Data, `"chat_key_changed":true`)
	n, err := db.GetEngine(t.Context()).Where("id > ? AND action = ?", before, "admin.setting.changed").Count(&audit_model.Entry{})
	require.NoError(t, err)
	assert.Zero(t, n)

	// the test request, and an unknown role
	admin.MakeRequest(t, NewRequest(t, "POST", "/admin/ai/test/chat"), http.StatusSeeOther)
	page = admin.MakeRequest(t, NewRequest(t, "GET", "/admin/ai"), http.StatusOK).Body.String()
	assert.Contains(t, page, "The provider answered with status 200.")
	admin.MakeRequest(t, NewRequest(t, "POST", "/admin/ai/test/other"), http.StatusNotFound)

	// a change of provider needs the acknowledgement again: the box is never shown ticked
	assert.Contains(t, page, `<input id="retention_acknowledged" name="retention_acknowledged" type="checkbox">`)
	assert.Contains(t, page, "Acknowledged for the current providers.")
	delete(form, "retention_acknowledged")
	form["chat_base_url"] = "https://other.invalid"
	admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/ai", form), http.StatusSeeOther)
	bumpSettingsRevision(t)
	assert.Equal(t, "https://fake.invalid", ai_service.LoadFresh(t.Context()).Chat.BaseURL)
	form["chat_model"] = "fake-model-2"
	form["chat_base_url"] = "https://fake.invalid"
	form["embedding_type"], form["embedding_base_url"], form["embedding_model"] = "fake", "https://fake.invalid", "fake-embed"
	form["retention_acknowledged"] = "on"
	admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/ai", form), http.StatusSeeOther)
	bumpSettingsRevision(t)
	s = ai_service.LoadFresh(t.Context())
	assert.True(t, s.Enabled && s.RetentionAcknowledged)
	assert.Equal(t, "fake-model-2", s.Chat.Model)

	// read-only maintenance: the test request only reads, a save is still refused
	defer setMaintenance(t, setting.MaintenanceReadOnly, time.Time{})()
	admin.MakeRequest(t, NewRequest(t, "GET", "/admin/ai"), http.StatusOK) // takes the earlier flash
	admin.MakeRequest(t, NewRequest(t, "POST", "/admin/ai/test/embedding"), http.StatusSeeOther)
	page = admin.MakeRequest(t, NewRequest(t, "GET", "/admin/ai"), http.StatusOK).Body.String()
	assert.Contains(t, page, "The provider answered with status 200.")
	form["chat_model"] = "fake-model-3"
	admin.MakeRequest(t, NewRequestWithValues(t, "POST", "/admin/ai", form), http.StatusSeeOther)
	assertMaintenanceFlash(t, admin)
	bumpSettingsRevision(t)
	assert.Equal(t, "fake-model-2", ai_service.LoadFresh(t.Context()).Chat.Model)
}
