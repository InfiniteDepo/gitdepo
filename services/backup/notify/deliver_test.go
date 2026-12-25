// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"testing"
	"time"

	backup_model "forgejo.org/models/backup"
	"forgejo.org/models/db"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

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
	view, err := GetView(t.Context(), c.ID)
	require.NoError(t, err)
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
		{Type: backup_model.ChannelHTTP, Name: new("a"), URL: new("https://example.com/"), Template: new("{{.Secrets.nope}}")},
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

	d = onlyDelivery(t, c.ID)
	assert.Equal(t, backup_model.DeliverySucceeded, d.Status)
	assert.Equal(t, ClassOK, d.Class)
	assert.Equal(t, http.StatusOK, d.StatusCode)
	assert.Equal(t, 1, d.Tries)
	// the history holds no secret: not the rendered payload, not the response
	for _, v := range []string{headerValue, secretValue, signKey, "response body"} {
		assert.NotContains(t, d.Data+d.Class, v)
	}

	// a test notification is sent at once
	td, err := SendTest(t.Context(), c.ID)
	require.NoError(t, err)
	assert.Equal(t, backup_model.DeliverySucceeded, td.Status)
	assert.Len(t, got(), 2)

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
