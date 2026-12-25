// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package audit_test

import (
	"testing"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	"forgejo.org/models/unittest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordAgentActor(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	actor := &audit_model.Actor{Type: audit_model.ActorUser, ID: -(1 << 32) - 7, Name: "token+7", Credential: audit_model.Credential{Type: audit_model.CredentialAccessToken, ID: 7, Agent: true}}
	require.NoError(t, audit_model.Record(audit_model.WithActor(t.Context(), actor), audit_model.Event{Action: "audit.exported"}))
	e := &audit_model.Entry{}
	_, err := db.GetEngine(t.Context()).Desc("id").Get(e)
	require.NoError(t, err)
	assert.Equal(t, actor.ID, e.ActorID)
	assert.EqualValues(t, 7, e.CredentialID)
	assert.JSONEq(t, `{"actor_agent":true}`, e.Data)

	actor.Credential.Agent = false
	require.NoError(t, audit_model.Record(audit_model.WithActor(t.Context(), actor), audit_model.Event{Action: "audit.exported"}))
	e = &audit_model.Entry{}
	_, err = db.GetEngine(t.Context()).Desc("id").Get(e)
	require.NoError(t, err)
	assert.NotContains(t, e.Data, "actor_agent")
}
