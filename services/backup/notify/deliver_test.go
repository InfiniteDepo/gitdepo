// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	auth_model "forgejo.org/models/auth"
	backup_model "forgejo.org/models/backup"
	"forgejo.org/models/db"
	"forgejo.org/models/unittest"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	"forgejo.org/services/mailer"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// long values, so that a search for them in rows or logs can't match by chance
const (
	headerValue = "Bearer header-value-0123456789abcdef"
	secretValue = "routing-key-0123456789abcdef"
	signKey     = "signing-key-0123456789abcdef"
)

type received struct {
	header http.Header
	body   string
}

func receiver(t *testing.T, statuses ...int) (*httptest.Server, func() []received) {
	var mu sync.Mutex
	var got []received
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, received{header: r.Header.Clone(), body: string(b)})
		status := http.StatusOK
		if len(statuses) > 0 {
			status = statuses[min(len(got), len(statuses))-1]
		}
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte("response body " + secretValue)) // never stored
	}))
	t.Cleanup(srv.Close)
	return srv, func() []received {
		mu.Lock()
		defer mu.Unlock()
		return append([]received(nil), got...)
	}
}

func httpChannel(t *testing.T, name, url, tmpl string) *backup_model.Channel {
	t.Helper()
	c, err := Save(t.Context(), 0, Input{
		Type: backup_model.ChannelHTTP, Name: new(name), URL: new(url), Template: new(tmpl),
		Headers:       &[]NameValue{{Name: "authorization", Value: headerValue}},
		Secrets:       &[]NameValue{{Name: "routing_key", Value: secretValue}},
		SigningSecret: new(signKey),
	})
	require.NoError(t, err)
	return c
}

func onlyDelivery(t *testing.T, channelID int64) *backup_model.Delivery {
	t.Helper()
	list, _, err := backup_model.FindDeliveries(t.Context(), channelID, db.ListOptions{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	return list[0]
}

func TestSaveHTTPChannel(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	t.Cleanup(test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback"))

	c := httpChannel(t, "pager", "http://127.0.0.1:1/hook", `{"k":"{{.Secrets.routing_key}}"}`)
	// the values are stored encrypted only
	for _, v := range []string{headerValue, secretValue, signKey} {
		assert.NotContains(t, c.Config, v)
	}
	assert.NotContains(t, c.Config, "/hook") // the URL is stored encrypted too
	view, err := GetView(t.Context(), c.ID)
	require.NoError(t, err)
	assert.Equal(t, "http://127.0.0.1:1/…", view.URL) // only its origin is shown
	assert.Equal(t, []string{"Authorization"}, view.HeaderNames)
	assert.Equal(t, []string{"routing_key"}, view.SecretNames)
	assert.True(t, view.Signed)

	// a header without a value keeps its value, on the same URL
	_, err = Save(t.Context(), c.ID, Input{Headers: &[]NameValue{{Name: "Authorization"}}})
	require.NoError(t, err)
	// a new URL needs every value again
	_, err = Save(t.Context(), c.ID, Input{URL: new("http://127.0.0.1:2/hook")})
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = Save(t.Context(), c.ID, Input{
		URL: new("http://127.0.0.1:2/hook"), Headers: &[]NameValue{{Name: "Authorization"}},
		Secrets: &[]NameValue{{Name: "routing_key", Value: "x"}}, SigningSecret: new("y"),
	})
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = Save(t.Context(), c.ID, Input{
		URL: new("http://127.0.0.1:2/hook"), Headers: &[]NameValue{{Name: "Authorization", Value: "z"}},
		Secrets: &[]NameValue{{Name: "routing_key", Value: "x"}}, SigningSecret: new("y"),
	})
	require.NoError(t, err)

	bad := []Input{
		{Type: backup_model.ChannelHTTP, Name: new("a"), URL: new("ftp://example.com/")},
		{Type: backup_model.ChannelHTTP, Name: new("a"), URL: new("https://user:pw@example.com/")},
		{Type: backup_model.ChannelHTTP, Name: new("a"), URL: new("https://example.com/"), Headers: &[]NameValue{{Name: "X-Hub-Signature-256", Value: "v"}}},
		{Type: backup_model.ChannelHTTP, Name: new("a"), URL: new("https://example.com/"), Headers: &[]NameValue{{Name: "X-A", Value: "a\r\nb"}}},
		{Type: backup_model.ChannelHTTP, Name: new("a"), URL: new("https://example.com/"), Headers: &[]NameValue{{Name: "X-A", Value: "a\x01b"}}},
		{Type: backup_model.ChannelHTTP, Name: new("a"), URL: new("https://example.com/"), Headers: &[]NameValue{{Name: "X-Backup-Timestamp", Value: "1"}}},
		{Type: backup_model.ChannelHTTP, Name: new("a"), URL: new("https://example.com/"), Template: new("{{range 9}}x{{end}}")},
		{Type: backup_model.ChannelHTTP, Name: new("a"), URL: new("https://example.com/"), Template: new("{{.Secrets.nope}}")},
		{Type: backup_model.ChannelHTTP, Name: new("a"), URL: new("https://example.com/"), Template: new("{{if len $.Run.URL.MarshalJSON}}{{end}}{}")},
		{Type: backup_model.ChannelHTTP, Name: new("a"), URL: new("https://example.com/"), ContentType: new("text/plain"), Template: new("{{.Run.StartedAt.String}}")},
		{Type: backup_model.ChannelHTTP, Name: new("a"), URL: new("https://example.com/"), Addresses: &[]string{"a@example.com"}},
		{Type: backup_model.ChannelHTTP, Name: new("Not Valid"), URL: new("https://example.com/")},
		{Type: backup_model.ChannelEmail, Name: new("a")},
		{Type: backup_model.ChannelEmail, Name: new("a"), Addresses: &[]string{"not an address"}},
		{Type: backup_model.ChannelEmail, Name: new("a"), OrgOwners: new(true)}, // not an org channel
		{Type: "slack", Name: new("a")},
		{Type: backup_model.ChannelEmail, Name: new("a"), OwnerID: 2, SiteAdmins: new(true)}, // user 2 is no organization
	}
	for i, in := range bad {
		_, err := Save(t.Context(), 0, in)
		require.ErrorIs(t, err, util.ErrInvalidArgument, i)
	}
	_, err = Save(t.Context(), 0, Input{Type: backup_model.ChannelHTTP, Name: new("pager"), URL: new("https://example.com/")})
	require.ErrorIs(t, err, util.ErrAlreadyExist)
	// an org channel may have the name of an instance channel
	_, err = Save(t.Context(), 0, Input{Type: backup_model.ChannelEmail, Name: new("pager"), OwnerID: 3, OrgOwners: new(true)})
	require.NoError(t, err)
}

func TestHostAllowList(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	srv, got := receiver(t)

	// the default policy (external) refuses a loopback address when saved
	_, err := Save(t.Context(), 0, Input{Type: backup_model.ChannelHTTP, Name: new("local"), URL: new(srv.URL)})
	require.ErrorIs(t, err, util.ErrInvalidArgument)

	// and a name that resolves to one when dialled
	cleanup := test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback")
	c := httpChannel(t, "local", strings.Replace(srv.URL, "127.0.0.1", "localhost", 1), "")
	cleanup()
	require.NoError(t, Notify(t.Context(), []int64{c.ID}, failedEvent()))
	d := onlyDelivery(t, c.ID)
	require.NoError(t, deliver(t.Context(), d.ID))
	d = onlyDelivery(t, c.ID)
	assert.Equal(t, backup_model.DeliveryFailed, d.Status)
	assert.Equal(t, ClassRefused, d.Class)
	assert.Equal(t, 1, d.Tries)
	assert.Empty(t, got())
}

func TestDeliverHTTP(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	t.Cleanup(test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback"))
	srv, got := receiver(t)

	lc, cleanup := test.NewLogChecker(log.DEFAULT, log.TRACE)
	defer cleanup()
	lc.Filter(headerValue, secretValue, signKey)

	tmpl := `{"routing_key":"{{.Secrets.routing_key}}","summary":{{json .Policy.Name}}}`
	c := httpChannel(t, "pager", srv.URL, tmpl)
	ev := failedEvent()
	require.NoError(t, Notify(t.Context(), []int64{c.ID, c.ID}, ev)) // one delivery per channel
	d := onlyDelivery(t, c.ID)
	assert.Equal(t, backup_model.DeliveryPending, d.Status)
	assert.EqualValues(t, 1842, d.RefID)
	require.NoError(t, deliver(t.Context(), d.ID))
	require.NoError(t, deliver(t.Context(), d.ID)) // done: claimed once only

	r := got()
	require.Len(t, r, 1)
	assert.JSONEq(t, `{"routing_key":"`+secretValue+`","summary":"nightly-\"platform\""}`, r[0].body)
	assert.Equal(t, headerValue, r[0].header.Get("Authorization"))
	assert.Equal(t, "application/json", r[0].header.Get("Content-Type"))
	assert.Equal(t, EventBackupFailed, r[0].header.Get("X-Backup-Event"))
	assert.Equal(t, "sha256="+Sign([]byte(signKey), []byte(r[0].body)), r[0].header.Get("X-Hub-Signature-256"))
	ts := r[0].header.Get("X-Backup-Timestamp")
	assert.NotEmpty(t, ts)
	assert.Equal(t, "sha256="+Sign([]byte(signKey), []byte(ts+"."+r[0].body)), r[0].header.Get("X-Backup-Signature-256"))

	d = onlyDelivery(t, c.ID)
	assert.Equal(t, backup_model.DeliverySucceeded, d.Status)
	assert.Equal(t, ClassOK, d.Class)
	assert.Equal(t, http.StatusOK, d.StatusCode)
	assert.Equal(t, 1, d.Tries)
	// the history holds no secret: not the rendered payload, not the response
	for _, v := range []string{headerValue, secretValue, signKey, "response body"} {
		assert.NotContains(t, d.Data+d.Class, v)
	}

	// a test notification is sent at once, and recorded in the audit log
	td, err := SendTest(t.Context(), c.ID)
	require.NoError(t, err)
	assert.Equal(t, backup_model.DeliverySucceeded, td.Status)
	assert.Len(t, got(), 2)
	unittest.AssertExistsAndLoadBean(t, &audit_model.Entry{Action: "admin.backup_channel.tested", TargetID: c.ID})

	// a test whose caller goes away during the send still stores its result
	ctx, cancel := context.WithCancel(t.Context())
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body) // so that the server sees the client go away
		cancel()
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	t.Cleanup(hang.Close)
	hc := httpChannel(t, "hang", hang.URL, "")
	_, err = SendTest(ctx, hc.ID)
	require.ErrorIs(t, err, context.Canceled) // reading the result back
	hd := onlyDelivery(t, hc.ID)
	assert.Equal(t, backup_model.DeliveryFailed, hd.Status)
	assert.Equal(t, ClassConnection, hd.Class)

	filtered, _ := lc.Check(100 * time.Millisecond)
	assert.Equal(t, []bool{false, false, false}, filtered, "a secret was logged")
}

func TestDeliverRetry(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	t.Cleanup(test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback"))
	start := time.Date(2026, 10, 4, 2, 0, 0, 0, time.UTC)
	timeutil.MockSet(start)
	defer timeutil.MockUnset()

	t.Run("5xx and 429 retry with backoff, then give up", func(t *testing.T) {
		srv, got := receiver(t, http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusBadGateway, http.StatusInternalServerError, http.StatusServiceUnavailable)
		c := httpChannel(t, "flaky", srv.URL, "")
		require.NoError(t, Notify(t.Context(), []int64{c.ID}, failedEvent()))
		id := onlyDelivery(t, c.ID).ID

		now := start
		waits := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute}
		for i, wait := range waits {
			require.NoError(t, deliver(t.Context(), id))
			d := onlyDelivery(t, c.ID)
			assert.Equal(t, backup_model.DeliveryRetrying, d.Status, i)
			assert.Equal(t, i+1, d.Tries)
			assert.Equal(t, timeutil.TimeStamp(now.Add(wait).Unix()), d.NextUnix, i)

			// not due yet: neither tried nor listed
			require.NoError(t, deliver(t.Context(), id))
			assert.Len(t, got(), i+1)
			ids, err := backup_model.DueDeliveryIDs(t.Context(), timeutil.TimeStampNow(), 0, 10)
			require.NoError(t, err)
			assert.NotContains(t, ids, id)

			now = now.Add(wait)
			timeutil.MockSet(now)
			ids, err = backup_model.DueDeliveryIDs(t.Context(), timeutil.TimeStampNow(), 0, 10)
			require.NoError(t, err)
			assert.Contains(t, ids, id)
		}
		assert.Equal(t, 30*time.Minute, now.Sub(start))
		require.NoError(t, deliver(t.Context(), id))
		d := onlyDelivery(t, c.ID)
		assert.Equal(t, backup_model.DeliveryFailed, d.Status)
		assert.Equal(t, MaxTries, d.Tries)
		assert.Equal(t, ClassStatus5xx, d.Class)
		assert.Equal(t, http.StatusServiceUnavailable, d.StatusCode)
		assert.Len(t, got(), MaxTries)
	})

	t.Run("4xx is a configuration error", func(t *testing.T) {
		srv, got := receiver(t, http.StatusUnauthorized)
		c := httpChannel(t, "unauthorized", srv.URL, "")
		require.NoError(t, Notify(t.Context(), []int64{c.ID}, failedEvent()))
		require.NoError(t, deliver(t.Context(), onlyDelivery(t, c.ID).ID))
		d := onlyDelivery(t, c.ID)
		assert.Equal(t, backup_model.DeliveryFailed, d.Status)
		assert.Equal(t, ClassStatus4xx, d.Class)
		assert.Equal(t, http.StatusUnauthorized, d.StatusCode)
		assert.Equal(t, 1, d.Tries)
		assert.Len(t, got(), 1)
	})

	t.Run("a redirect is not followed", func(t *testing.T) {
		srv, got := receiver(t, http.StatusFound)
		c := httpChannel(t, "redirect", srv.URL, "")
		require.NoError(t, Notify(t.Context(), []int64{c.ID}, failedEvent()))
		require.NoError(t, deliver(t.Context(), onlyDelivery(t, c.ID).ID))
		d := onlyDelivery(t, c.ID)
		assert.Equal(t, backup_model.DeliveryFailed, d.Status)
		assert.Equal(t, ClassStatus3xx, d.Class)
		assert.Len(t, got(), 1)
	})

	t.Run("connection failure retries", func(t *testing.T) {
		srv, _ := receiver(t)
		c := httpChannel(t, "gone", srv.URL, "")
		srv.Close()
		require.NoError(t, Notify(t.Context(), []int64{c.ID}, failedEvent()))
		require.NoError(t, deliver(t.Context(), onlyDelivery(t, c.ID).ID))
		d := onlyDelivery(t, c.ID)
		assert.Equal(t, backup_model.DeliveryRetrying, d.Status)
		assert.Equal(t, ClassConnection, d.Class)
	})

	t.Run("a try left in sending by a stopped instance is taken over", func(t *testing.T) {
		srv, got := receiver(t)
		c := httpChannel(t, "stale", srv.URL, "")
		require.NoError(t, Notify(t.Context(), []int64{c.ID}, failedEvent()))
		id := onlyDelivery(t, c.ID).ID
		now := timeutil.TimeStampNow()
		ok, err := backup_model.ClaimDelivery(t.Context(), id, now, now.Add(-600))
		require.NoError(t, err)
		require.True(t, ok)
		require.NoError(t, deliver(t.Context(), id)) // in sending: not due
		assert.Empty(t, got())

		timeutil.MockSet(now.AsTime().Add(staleSending + time.Second))
		require.NoError(t, deliver(t.Context(), id))
		d := onlyDelivery(t, c.ID)
		assert.Equal(t, backup_model.DeliverySucceeded, d.Status)
		assert.Equal(t, 2, d.Tries)
		assert.Len(t, got(), 1)
	})
}

// A delivery whose channel is gone ends at once, and one left in sending with no try left ends when polled.
func TestDeliverWithoutChannel(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	t.Cleanup(test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback"))
	defer timeutil.MockUnset()

	require.ErrorIs(t, Notify(t.Context(), []int64{9999}, failedEvent()), util.ErrNotExist)
	assert.Zero(t, unittest.GetCount(t, &backup_model.Delivery{}))

	d := &backup_model.Delivery{ChannelID: 9999, Event: EventBackupFailed, Data: "{}"}
	require.NoError(t, backup_model.InsertDelivery(t.Context(), d))
	require.NoError(t, deliver(t.Context(), d.ID))
	d, err := backup_model.GetDelivery(t.Context(), d.ID)
	require.NoError(t, err)
	assert.Equal(t, backup_model.DeliveryFailed, d.Status)
	assert.Equal(t, ClassChannelMissing, d.Class)

	// stale rows: one with tries left is due again, one without and a test are ended
	srv, _ := receiver(t)
	c := httpChannel(t, "stale", srv.URL, "")
	now := timeutil.TimeStampNow()
	rows := map[string]*backup_model.Delivery{
		"left":  {ChannelID: c.ID, Event: EventBackupFailed, Data: "{}"},
		"spent": {ChannelID: c.ID, Event: EventBackupFailed, Data: "{}"},
		"test":  {ChannelID: c.ID, Event: EventTest, Data: "{}"},
	}
	for name, r := range rows {
		require.NoError(t, backup_model.InsertDelivery(t.Context(), r))
		tries := map[string]int{"left": 2, "spent": MaxTries, "test": 1}[name]
		_, err := db.GetEngine(t.Context()).ID(r.ID).Cols("status", "tries", "updated_unix").
			Update(&backup_model.Delivery{Status: backup_model.DeliverySending, Tries: tries, UpdatedUnix: now})
		require.NoError(t, err)
	}
	timeutil.MockSet(now.AsTime().Add(staleSending + time.Second))
	later := timeutil.TimeStampNow()
	ids, err := backup_model.DueDeliveryIDs(t.Context(), later, later.Add(-int64(staleSending.Seconds())), 100)
	require.NoError(t, err)
	assert.Equal(t, []int64{rows["left"].ID}, ids)
	PushDue(t.Context())
	for name, status := range map[string]string{"left": backup_model.DeliverySending, "spent": backup_model.DeliveryFailed, "test": backup_model.DeliveryFailed} {
		r, err := backup_model.GetDelivery(t.Context(), rows[name].ID)
		require.NoError(t, err)
		assert.Equal(t, status, r.Status, name)
		if status == backup_model.DeliveryFailed {
			assert.Equal(t, ClassInterrupted, r.Class, name)
		}
	}

	// finished rows are cleaned up after a while, others stay
	n, err := backup_model.DeleteFinishedDeliveries(t.Context(), later.Add(1))
	require.NoError(t, err)
	assert.EqualValues(t, 3, n) // the missing channel's, spent and test
	assert.Equal(t, 1, unittest.GetCount(t, &backup_model.Delivery{}))
}

func TestRecipients(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ch := &backup_model.Channel{OwnerID: 3, Type: backup_model.ChannelEmail}
	cfg := &backup_model.ChannelConfig{Addresses: []string{"ops@example.com", "USER2@example.com"}, SiteAdmins: true, OrgOwners: true}

	// user 1 is the admin, user 2 the owner of org 3; user 2 is listed already (any case)
	to, err := recipients(t.Context(), ch, cfg)
	require.NoError(t, err)
	assert.Equal(t, []string{"ops@example.com", "USER2@example.com", "user1@example.com"}, to)

	// an inactive user and one who turned mail off are left out; an explicit address always stays
	_, err = db.GetEngine(t.Context()).ID(1).Cols("email_notifications_preference").Update(&user_model.User{EmailNotificationsPreference: user_model.EmailNotificationsDisabled})
	require.NoError(t, err)
	cfg.Addresses = nil
	to, err = recipients(t.Context(), ch, cfg)
	require.NoError(t, err)
	assert.Equal(t, []string{"user2@example.com"}, to)
	_, err = db.GetEngine(t.Context()).ID(2).Cols("is_active").Update(&user_model.User{IsActive: false})
	require.NoError(t, err)
	to, err = recipients(t.Context(), ch, cfg)
	require.NoError(t, err)
	assert.Empty(t, to)
}

// An owner the organization's two-factor requirement blocks is no acting owner, and gets no mail.
func TestRecipientsTwoFactor(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ch := &backup_model.Channel{OwnerID: 3, Type: backup_model.ChannelEmail}
	cfg := &backup_model.ChannelConfig{OrgOwners: true}
	to, err := recipients(t.Context(), ch, cfg)
	require.NoError(t, err)
	assert.Equal(t, []string{"user2@example.com"}, to)

	_, err = db.GetEngine(t.Context()).ID(3).Cols("require_two_factor").Update(&user_model.User{RequireTwoFactor: true})
	require.NoError(t, err)
	to, err = recipients(t.Context(), ch, cfg)
	require.NoError(t, err)
	assert.Empty(t, to)

	// with a second factor the owner acts as one again
	require.NoError(t, db.Insert(t.Context(), &auth_model.TwoFactor{UID: 2}))
	to, err = recipients(t.Context(), ch, cfg)
	require.NoError(t, err)
	assert.Equal(t, []string{"user2@example.com"}, to)

	// a site admin is mailed as a site admin, whatever an organization requires
	cfg.SiteAdmins = true
	_, err = db.GetEngine(t.Context()).Where("uid = 2").Delete(&auth_model.TwoFactor{})
	require.NoError(t, err)
	to, err = recipients(t.Context(), ch, cfg)
	require.NoError(t, err)
	assert.Equal(t, []string{"user1@example.com"}, to)
}

// The owners of an organization in the trash can't see or act on it, so they get no mail; site admins and listed
// addresses still do.
func TestRecipientsTrashedOrg(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ch := &backup_model.Channel{OwnerID: 3, Type: backup_model.ChannelEmail}
	cfg := &backup_model.ChannelConfig{Addresses: []string{"ops@example.com"}, SiteAdmins: true, OrgOwners: true}
	to, err := recipients(t.Context(), ch, cfg)
	require.NoError(t, err)
	assert.Equal(t, []string{"ops@example.com", "user1@example.com", "user2@example.com"}, to)

	_, err = db.GetEngine(t.Context()).Exec("UPDATE `user` SET trashed_unix = 1 WHERE id = 3")
	require.NoError(t, err)
	to, err = recipients(t.Context(), ch, cfg)
	require.NoError(t, err)
	assert.Equal(t, []string{"ops@example.com", "user1@example.com"}, to)
	to, err = recipients(t.Context(), ch, &backup_model.ChannelConfig{OrgOwners: true})
	require.NoError(t, err)
	assert.Empty(t, to)
}

// A channel whose organization row is gone has no owners to mail; site admins and listed addresses still get it.
// Any other error of the lookup fails the delivery.
func TestRecipientsMissingOrg(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ch := &backup_model.Channel{OwnerID: 99999, Type: backup_model.ChannelEmail}
	cfg := &backup_model.ChannelConfig{Addresses: []string{"ops@example.com"}, SiteAdmins: true, OrgOwners: true}
	to, err := recipients(t.Context(), ch, cfg)
	require.NoError(t, err)
	assert.Equal(t, []string{"ops@example.com", "user1@example.com"}, to)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = recipients(ctx, ch, &backup_model.ChannelConfig{Addresses: []string{"ops@example.com"}, OrgOwners: true})
	require.ErrorIs(t, err, context.Canceled)
}

// A template that builds many values below the limit of one is refused when it's saved (the sample has every
// failure an event can carry), and one stored anyway stops early when it's sent.
func TestCostlyTemplate(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	t.Cleanup(test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback"))
	srv, got := receiver(t)
	costly := `{{range .Failures}}` + strings.Repeat(`{{if len (printf "%q%q" $.Failures $.Failures)}}{{end}}`, 280) + `{{end}}{}`
	require.LessOrEqual(t, len(costly), maxTemplate)

	// one such value for each failure is too much already, and the same template without the range is fine
	c := httpChannel(t, "pager", srv.URL, "")
	for _, tmpl := range []string{costly, `{{range .Failures}}{{if len (printf "%q%q" $.Failures $.Failures)}}{{end}}{{end}}{}`} {
		_, err := Save(t.Context(), c.ID, Input{Template: new(tmpl)})
		require.ErrorIs(t, err, util.ErrInvalidArgument)
	}
	_, err := Save(t.Context(), c.ID, Input{Template: new(`{{if len (printf "%q%q" $.Failures $.Failures)}}{{end}}{}`)})
	require.NoError(t, err)

	c, err = backup_model.GetChannel(t.Context(), c.ID)
	require.NoError(t, err)
	cfg, err := c.ParseConfig()
	require.NoError(t, err)
	cfg.Template = costly
	require.NoError(t, c.SetConfig(cfg))
	require.NoError(t, backup_model.UpdateChannel(t.Context(), c))
	require.NoError(t, Notify(t.Context(), []int64{c.ID}, *fullEvent(t)))
	start := time.Now()
	used := allocated(func() { require.NoError(t, deliver(t.Context(), onlyDelivery(t, c.ID).ID)) })
	assert.Less(t, used, uint64(16<<20))
	assert.Less(t, time.Since(start), 2*time.Second)
	d := onlyDelivery(t, c.ID)
	assert.Equal(t, backup_model.DeliveryFailed, d.Status)
	assert.Equal(t, ClassTemplate, d.Class)
	assert.Empty(t, got())
}

// A template that builds a large value is refused when it's saved, and one stored anyway when it's sent; the sample
// is rendered outside the transaction of the save.
func TestGrowingTemplate(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	t.Cleanup(test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback"))
	srv, got := receiver(t)

	var saveErr error
	used := allocated(func() {
		_, saveErr = Save(t.Context(), 0, Input{Type: backup_model.ChannelHTTP, Name: new("grow"), URL: new(srv.URL), Template: new(doublingTemplate())})
	})
	require.ErrorIs(t, saveErr, util.ErrInvalidArgument)
	assert.Less(t, used, uint64(16<<20))
	assert.Equal(t, 0, unittest.GetCount(t, &backup_model.Channel{}))

	rendered := 0
	defer test.MockVariableValue(&renderSample, func(ctx context.Context, cfg *backup_model.ChannelConfig) error {
		rendered++
		assert.False(t, db.InTransaction(ctx))
		return validateConfig(ctx, cfg)
	})()
	c := httpChannel(t, "pager", srv.URL, `{"k":"{{.Secrets.routing_key}}"}`)
	assert.Equal(t, 1, rendered)
	// the stored secret names are what the sample is rendered with
	_, err := Save(t.Context(), c.ID, Input{Template: new(`{"k":"{{.Secrets.other}}"}`)})
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = Save(t.Context(), c.ID, Input{Secrets: &[]NameValue{}})
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	_, err = Save(t.Context(), c.ID, Input{Template: new(`{"k":{{json .Secrets.routing_key}}}`)})
	require.NoError(t, err)
	assert.Equal(t, 4, rendered)
	// every save of a channel with a template renders its sample
	_, err = Save(t.Context(), c.ID, Input{IsActive: new(true)})
	require.NoError(t, err)
	assert.Equal(t, 5, rendered)

	// a template stored before the check: the send refuses it
	c, err = backup_model.GetChannel(t.Context(), c.ID)
	require.NoError(t, err)
	cfg, err := c.ParseConfig()
	require.NoError(t, err)
	cfg.Template = doublingTemplate()
	require.NoError(t, c.SetConfig(cfg))
	require.NoError(t, backup_model.UpdateChannel(t.Context(), c))
	require.NoError(t, Notify(t.Context(), []int64{c.ID}, failedEvent()))
	used = allocated(func() { require.NoError(t, deliver(t.Context(), onlyDelivery(t, c.ID).ID)) })
	assert.Less(t, used, uint64(16<<20))
	d := onlyDelivery(t, c.ID)
	assert.Equal(t, backup_model.DeliveryFailed, d.Status)
	assert.Equal(t, ClassTemplate, d.Class)
	assert.Empty(t, got())
}

// A temporary SMTP error retries only the recipients not mailed yet.
func TestSendEmail(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	defer test.MockVariableValue(&setting.MailService, &setting.Mailer{From: "gitdepo@example.com"})()
	var mailed []string
	fail := map[string]bool{"b@example.com": true}
	defer test.MockVariableValue(&sendMail, func(to string, m mailer.BackupMail) error {
		if fail[to] {
			delete(fail, to)
			return &textproto.Error{Code: 451, Msg: "later"}
		}
		mailed = append(mailed, to)
		return nil
	})()

	c, err := Save(t.Context(), 0, Input{Type: backup_model.ChannelEmail, Name: new("ops"), Addresses: &[]string{"a@example.com", "b@example.com", "c@example.com"}})
	require.NoError(t, err)
	require.NoError(t, Notify(t.Context(), []int64{c.ID}, failedEvent()))
	id := onlyDelivery(t, c.ID).ID
	require.NoError(t, deliver(t.Context(), id))
	d := onlyDelivery(t, c.ID)
	assert.Equal(t, backup_model.DeliveryRetrying, d.Status)
	assert.Equal(t, ClassSMTPTemporary, d.Class)
	assert.Equal(t, 451, d.StatusCode)
	assert.NotContains(t, d.Sent, "example.com") // hashes, not addresses
	assert.Equal(t, []string{"a@example.com"}, mailed)
	// keyed by the instance's secret and the delivery, so that a list of addresses doesn't give the hashes back
	plain := sha256.Sum256([]byte("a@example.com"))
	assert.NotContains(t, d.Sent, hex.EncodeToString(plain[:8]))
	assert.Equal(t, `["`+addressHash(id, "A@example.com")+`"]`, d.Sent)
	assert.NotEqual(t, addressHash(id, "a@example.com"), addressHash(id+1, "a@example.com"))
	func() {
		defer test.MockVariableValue(&setting.SecretKey, setting.SecretKey+"x")()
		assert.NotEqual(t, d.Sent, `["`+addressHash(id, "a@example.com")+`"]`)
	}()

	timeutil.MockSet(time.Now().Add(time.Hour))
	defer timeutil.MockUnset()
	require.NoError(t, deliver(t.Context(), id))
	d = onlyDelivery(t, c.ID)
	assert.Equal(t, backup_model.DeliverySucceeded, d.Status)
	assert.Equal(t, []string{"a@example.com", "b@example.com", "c@example.com"}, mailed)
}

func TestClassifyMailError(t *testing.T) {
	cases := []struct {
		err   error
		class string
		retry bool
	}{
		{&textproto.Error{Code: 421, Msg: "try later"}, ClassSMTPTemporary, true},
		{errors.Join(errors.New("failed to issue RCPT command"), &textproto.Error{Code: 450}), ClassSMTPTemporary, true},
		{&textproto.Error{Code: 550, Msg: "no such user"}, ClassSMTPPermanent, false},
		{errors.New("failed to establish network connection to SMTP server"), ClassSMTPTemporary, true},
	}
	for _, c := range cases {
		r := classifyMailError(c.err)
		assert.Equal(t, c.class, r.class, c.err.Error())
		assert.Equal(t, c.retry, r.retry, c.err.Error())
	}
}
