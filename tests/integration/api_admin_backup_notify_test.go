// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package integration

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"sync"
	"testing"

	auth_model "forgejo.org/models/auth"
	backup_model "forgejo.org/models/backup"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/setting"
	api "forgejo.org/modules/structs"
	"forgejo.org/modules/test"
	backup_notify "forgejo.org/services/backup/notify"
	"forgejo.org/services/mailer"
	"forgejo.org/tests"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const backupNotifyHeader = "Bearer backup-notify-header-0123456789"

func TestAPIAdminBackupNotificationChannels(t *testing.T) {
	defer tests.PrepareTestEnv(t)()
	const base = "/api/v1/admin/backup/notification-channels"
	adminToken := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteAdmin)

	t.Run("site admins only", func(t *testing.T) {
		userToken := getUserToken(t, "user2", auth_model.AccessTokenScopeWriteAdmin)
		MakeRequest(t, NewRequest(t, "GET", base).AddTokenAuth(userToken), http.StatusForbidden)
		readToken := getUserToken(t, "user1", auth_model.AccessTokenScopeReadAdmin)
		MakeRequest(t, NewRequestWithJSON(t, "POST", base, &api.CreateBackupNotificationChannelOption{
			Name: "ops", Type: "email", Addresses: []string{"ops@example.com"},
		}).AddTokenAuth(readToken), http.StatusForbidden)
		userScope := getUserToken(t, "user1", auth_model.AccessTokenScopeWriteUser)
		MakeRequest(t, NewRequest(t, "GET", base).AddTokenAuth(userScope), http.StatusForbidden)
		MakeRequest(t, NewRequest(t, "GET", base), http.StatusUnauthorized)
	})

	t.Run("email channel", func(t *testing.T) {
		var mu sync.Mutex
		var sent []*mailer.Message
		defer test.MockVariableValue(&mailer.SendSync, func(msg *mailer.Message) error {
			mu.Lock()
			defer mu.Unlock()
			sent = append(sent, msg)
			if len(sent) == 1 {
				return fmt.Errorf("failed to issue RCPT command: %w", &textproto.Error{Code: 451, Msg: "try later"})
			}
			return nil
		})()

		since := auditMaxID(t)
		resp := MakeRequest(t, NewRequestWithJSON(t, "POST", base, &api.CreateBackupNotificationChannelOption{
			Name: "ops", Type: "email", Addresses: []string{"ops@example.com"}, SiteAdmins: true,
		}).AddTokenAuth(adminToken), http.StatusCreated)
		ch := decodeBackup[api.BackupNotificationChannel](t, resp)
		assert.Equal(t, []string{"ops@example.com"}, ch.Addresses)
		assert.True(t, ch.SiteAdmins)
		e := auditOne(t, since, "admin.backup_channel.created")
		assert.Equal(t, "ops", e.TargetName)

		// a temporary SMTP error is retried
		require.NoError(t, backup_notify.Notify(t.Context(), []int64{ch.ID}, backup_notify.Event{
			Event: backup_notify.EventBackupFailed, Policy: backup_notify.Policy{ID: 3, Name: "nightly"},
			Summary:  backup_notify.Summary{ReposTotal: 2, ReposFailed: 1},
			Failures: []backup_notify.Failure{{Repo: "org3/repo3", Stage: "upload", Error: "storage: 403"}},
		}))
		resp = MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("%s/%d/deliveries", base, ch.ID)).AddTokenAuth(adminToken), http.StatusOK)
		list := decodeBackup[[]*api.BackupNotificationDelivery](t, resp)
		require.Len(t, list, 1)
		assert.Equal(t, backup_model.DeliveryRetrying, list[0].Status)
		assert.Equal(t, backup_notify.ClassSMTPTemporary, list[0].Class)
		assert.Equal(t, 451, list[0].StatusCode)
		assert.NotNil(t, list[0].Next)

		// the test notification goes to the address and the site admin (user1)
		since = auditMaxID(t)
		resp = MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("%s/%d/test", base, ch.ID)).AddTokenAuth(adminToken), http.StatusOK)
		auditOne(t, since, "admin.backup_channel.tested")
		d := decodeBackup[api.BackupNotificationDelivery](t, resp)
		assert.Equal(t, backup_model.DeliverySucceeded, d.Status)
		assert.Equal(t, "test", d.Event)
		mu.Lock()
		require.Len(t, sent, 3)
		assert.Equal(t, "ops@example.com", sent[1].To)
		assert.Equal(t, "user1@example.com", sent[2].To)
		assert.Contains(t, sent[0].Body, "org3/repo3")
		mu.Unlock()
	})

	t.Run("http channel", func(t *testing.T) {
		// the default host policy (external) refuses a loopback address
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusAccepted)
		}))
		defer srv.Close()
		create := &api.CreateBackupNotificationChannelOption{
			Name: "pager", Type: "http", URL: srv.URL,
			Headers:  []*api.BackupNotificationValue{{Name: "Authorization", Value: backupNotifyHeader}},
			Template: `{"summary":{{json .Policy.Name}}}`,
		}
		undo := test.MockVariableValue(&setting.Webhook.AllowedHostList, "")
		MakeRequest(t, NewRequestWithJSON(t, "POST", base, create).AddTokenAuth(adminToken), http.StatusUnprocessableEntity)
		undo()

		resp := MakeRequest(t, NewRequestWithJSON(t, "POST", base, create).AddTokenAuth(adminToken), http.StatusCreated)
		ch := decodeBackup[api.BackupNotificationChannel](t, resp)
		assert.Equal(t, []string{"Authorization"}, ch.HeaderNames)
		assert.Equal(t, srv.URL+"/…", ch.URL) // only the origin
		create.URL = srv.URL + "/hook?token=abc"
		assert.NotContains(t, resp.Body.String(), backupNotifyHeader)
		MakeRequest(t, NewRequestWithJSON(t, "POST", base, create).AddTokenAuth(adminToken), http.StatusConflict)
		assert.NotContains(t, MakeRequest(t, NewRequest(t, "GET", base).AddTokenAuth(adminToken), http.StatusOK).Body.String(), "token=abc")

		bad := `{{.Nope}}`
		MakeRequest(t, NewRequestWithJSON(t, "PATCH", fmt.Sprintf("%s/%d", base, ch.ID), &api.EditBackupNotificationChannelOption{Template: &bad}).AddTokenAuth(adminToken), http.StatusUnprocessableEntity)

		since := auditMaxID(t)
		active := false
		resp = MakeRequest(t, NewRequestWithJSON(t, "PATCH", fmt.Sprintf("%s/%d", base, ch.ID), &api.EditBackupNotificationChannelOption{IsActive: &active}).AddTokenAuth(adminToken), http.StatusOK)
		assert.False(t, decodeBackup[api.BackupNotificationChannel](t, resp).IsActive)
		e := auditOne(t, since, "admin.backup_channel.updated")
		assert.NotContains(t, e.Data, backupNotifyHeader)

		resp = MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("%s/%d/test", base, ch.ID)).AddTokenAuth(adminToken), http.StatusOK)
		assert.Equal(t, backup_notify.ClassChannelInactive, decodeBackup[api.BackupNotificationDelivery](t, resp).Class)

		active = true
		MakeRequest(t, NewRequestWithJSON(t, "PATCH", fmt.Sprintf("%s/%d", base, ch.ID), &api.EditBackupNotificationChannelOption{IsActive: &active}).AddTokenAuth(adminToken), http.StatusOK)
		since = auditMaxID(t)
		resp = MakeRequest(t, NewRequest(t, "POST", fmt.Sprintf("%s/%d/test", base, ch.ID)).AddTokenAuth(adminToken), http.StatusOK)
		auditOne(t, since, "admin.backup_channel.tested")
		d := decodeBackup[api.BackupNotificationDelivery](t, resp)
		assert.Equal(t, backup_model.DeliverySucceeded, d.Status)
		assert.Equal(t, http.StatusAccepted, d.StatusCode)

		resp = MakeRequest(t, NewRequest(t, "GET", base).AddTokenAuth(adminToken), http.StatusOK)
		assert.Len(t, decodeBackup[[]*api.BackupNotificationChannel](t, resp), 2)
		assert.NotContains(t, resp.Body.String(), backupNotifyHeader)

		since = auditMaxID(t)
		MakeRequest(t, NewRequest(t, "DELETE", fmt.Sprintf("%s/%d", base, ch.ID)).AddTokenAuth(adminToken), http.StatusNoContent)
		auditOne(t, since, "admin.backup_channel.deleted")
		MakeRequest(t, NewRequest(t, "GET", fmt.Sprintf("%s/%d", base, ch.ID)).AddTokenAuth(adminToken), http.StatusNotFound)
		unittest.AssertCount(t, &backup_model.Delivery{ChannelID: ch.ID}, 0)
	})

	t.Run("org channels go with their organization", func(t *testing.T) {
		resp := MakeRequest(t, NewRequestWithJSON(t, "POST", base, &api.CreateBackupNotificationChannelOption{
			Name: "owners", Type: "email", Org: "org3", OrgOwners: true,
		}).AddTokenAuth(adminToken), http.StatusCreated)
		ch := decodeBackup[api.BackupNotificationChannel](t, resp)
		assert.Equal(t, "org3", ch.Org)
		assert.EqualValues(t, 3, ch.OrgID)
		require.NoError(t, backup_model.DeleteOwnerChannels(t.Context(), 3))
		unittest.AssertNotExistsBean(t, &backup_model.Channel{ID: ch.ID})
	})
}

func decodeBackup[T any](t *testing.T, resp *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	DecodeJSON(t, resp, &v)
	return v
}
