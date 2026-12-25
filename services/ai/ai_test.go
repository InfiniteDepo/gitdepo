// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package ai

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	system_model "forgejo.org/models/system"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/setting/config"
	"forgejo.org/modules/test"
	"forgejo.org/modules/util"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testKey = "sk-unit-test-key-0123456789"

// lastRevision is the highest settings revision a test has used: the fixtures reset the revision, so without a new
// one a cached value of an earlier test would be served.
var lastRevision int

func reset(t *testing.T) context.Context {
	t.Helper()
	unittest.PrepareTestEnv(t)
	require.NoError(t, system_model.SetSettings(t.Context(), map[string]string{setting.Config().AI.DynKey(): ""}))
	lastRevision = max(lastRevision, system_model.GetRevision(t.Context())) + 1
	_, err := db.Exec(t.Context(), "UPDATE system_setting SET version=? WHERE setting_key='revision'", lastRevision)
	require.NoError(t, err)
	config.GetDynGetter().InvalidateCache()
	testMu.Lock()
	clear(testLast)
	testMu.Unlock()
	t.Cleanup(test.MockVariableValue(&setting.SecretKey, "ai-unit-test-secret-key"))
	return audit_model.WithSystem(t.Context(), "test")
}

func allowLoopback(t *testing.T) {
	t.Helper()
	t.Cleanup(test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback"))
}

func chat(typ, baseURL, model, key string) Input {
	in := Input{Chat: ProviderInput{Type: &typ, BaseURL: &baseURL, Model: &model}}
	if key != "" {
		in.Chat.Key = &key
	}
	return in
}

func entries(t *testing.T, action string) []*audit_model.Entry {
	t.Helper()
	var es []*audit_model.Entry
	require.NoError(t, db.GetEngine(t.Context()).Where("action = ?", action).OrderBy("id").Find(&es))
	return es
}

func storedRaw(t *testing.T) string {
	t.Helper()
	v, _, err := system_model.GetSettingForUpdate(t.Context(), setting.Config().AI.DynKey())
	require.NoError(t, err)
	return v
}

func instanceHost(t *testing.T) string {
	t.Helper()
	u, err := url.Parse(setting.AppURL)
	require.NoError(t, err)
	require.NotEmpty(t, u.Hostname())
	return u.Hostname()
}

func TestSaveValidation(t *testing.T) {
	ctx := reset(t)
	for name, in := range map[string]Input{
		"unknown type":         chat("other", "https://llm.example", "m", ""),
		"bad model":            chat("openai", "https://llm.example", "a model", ""),
		"dot-dot model":        chat("openai", "https://llm.example", "a/../b", ""),
		"dot-dot model end":    chat("openai", "https://llm.example", "a/..", ""),
		"dot model":            chat("openai", "https://llm.example", "a/./b", ""),
		"ftp":                  chat("openai", "ftp://llm.example", "m", ""),
		"user info":            chat("openai", "https://u:p@llm.example", "m", ""),
		"query":                chat("openai", "https://llm.example/v1?x=1", "m", ""),
		"fragment":             chat("openai", "https://llm.example/v1#x", "m", ""),
		"no host":              chat("openai", "https:///v1", "m", ""),
		"key over http":        chat("openai", "http://llm.example/v1", "m", testKey),
		"short key":            chat("openai", "https://llm.example/v1", "m", "short"),
		"key with newline":     chat("openai", "https://llm.example/v1", "m", "abcdefgh\nijk"),
		"blocked address":      chat("openai", "https://10.0.0.1/v1", "m", ""),
		"instance itself":      chat("openai", strings.TrimSuffix(setting.AppURL, "/"), "m", ""),
		"instance, other port": chat("openai", "https://"+instanceHost(t)+":9999/v1", "m", ""),
		"anthropic embedder":   {Embedding: ProviderInput{Type: new("anthropic"), Model: new("m")}},
		"on without provider":  {Enabled: new(true), RetentionAcknowledged: new(true)},
		"on without acknowledgement": func() Input {
			in := chat("openai", "", "gpt", testKey)
			in.Enabled = new(true)
			return in
		}(),
		"bad plain http host": {PlainHTTPHosts: &[]string{"bad host!"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Save(ctx, in)
			require.ErrorIs(t, err, util.ErrInvalidArgument)
		})
	}
	assert.Empty(t, storedRaw(t))
	assert.Empty(t, entries(t, "admin.ai.settings_changed"))
}

func TestSaveKeysAndAudit(t *testing.T) {
	ctx := reset(t)
	in := chat("openai", "", "gpt-test", testKey)
	in.Enabled, in.RetentionAcknowledged = new(true), new(true)
	s, err := Save(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, "https://api.openai.com/v1", s.Chat.BaseURL)
	raw := storedRaw(t)
	assert.NotContains(t, raw, testKey, "the key is stored encrypted")
	k, err := key(LoadFresh(t.Context()).Chat)
	require.NoError(t, err)
	assert.Equal(t, testKey, k)

	es := entries(t, "admin.ai.settings_changed")
	require.Len(t, es, 1)
	assert.NotContains(t, es[0].Data, testKey)
	assert.NotContains(t, es[0].Data, s.Chat.KeyEnc)
	assert.Contains(t, es[0].Data, `"chat_key_changed":true`)
	assert.Contains(t, es[0].Data, `"chat_model":"gpt-test"`)
	assert.Empty(t, entries(t, "admin.setting.changed"), "SetSettings leaves the AI settings to their own entry")

	// an empty key keeps the stored one; saving nothing new records nothing
	_, err = Save(ctx, chat("openai", "https://api.openai.com/v1", "gpt-test", ""))
	require.NoError(t, err)
	assert.Equal(t, raw, storedRaw(t))
	assert.Len(t, entries(t, "admin.ai.settings_changed"), 1)

	// a new address needs the key again (or the key removed), so the stored key never goes to it
	_, err = Save(ctx, chat("openai", "https://llm.example/v1", "gpt-test", ""))
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	assert.Equal(t, raw, storedRaw(t))
	_, err = Save(ctx, chat("anthropic", "", "claude", ""))
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	// the type alone counts as a new address, with the base URL as it was
	_, err = Save(ctx, chat("anthropic", "https://api.openai.com/v1", "claude", ""))
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	assert.Equal(t, raw, storedRaw(t))
	in = chat("openai", "https://llm.example/v1", "gpt-test", "")
	in.Chat.ClearKey, in.RetentionAcknowledged = true, new(true)
	s, err = Save(ctx, in)
	require.NoError(t, err)
	assert.Empty(t, s.Chat.KeyEnc)
	es = entries(t, "admin.ai.settings_changed")
	require.Len(t, es, 2)
	assert.Contains(t, es[1].Data, `"chat_base_url":"https://llm.example/v1"`)
	assert.Contains(t, es[1].Data, `"chat_key_changed":true`)

	// a key over plain http only to a listed host; turning off the provider removes its key
	hosts := []string{" Ollama.Internal ", "ollama.internal"}
	in = chat("openai", "http://ollama.internal:11434/v1", "llama", testKey)
	in.PlainHTTPHosts, in.RetentionAcknowledged = &hosts, new(true)
	s, err = Save(ctx, in)
	require.NoError(t, err)
	assert.Equal(t, []string{"ollama.internal"}, s.PlainHTTPHosts)
	s, err = Save(ctx, Input{Chat: ProviderInput{Type: new("")}, Enabled: new(false)})
	require.NoError(t, err)
	assert.Equal(t, setting.AIProvider{}, s.Chat)
}

// probeServer answers the model list and counts the requests.
func probeServer(t *testing.T, check func(r *http.Request)) (*httptest.Server, *atomic.Int32) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		check(r)
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func plainHTTPLoopback(in Input) Input {
	in.PlainHTTPHosts = &[]string{"127.0.0.1"}
	return in
}

func TestTestRequest(t *testing.T) {
	t.Run("openai", func(t *testing.T) {
		ctx := reset(t)
		allowLoopback(t)
		srv, n := probeServer(t, func(r *http.Request) {
			assert.Equal(t, "/v1/models", r.URL.Path)
			assert.Equal(t, "Bearer "+testKey, r.Header.Get("Authorization"))
		})
		_, err := Save(ctx, plainHTTPLoopback(chat("openai", srv.URL+"/v1", "gpt", testKey)))
		require.NoError(t, err)
		res, err := Test(t.Context(), 1, RoleChat)
		require.NoError(t, err)
		assert.Equal(t, TestResult{Status: http.StatusOK}, res)
		assert.EqualValues(t, 1, n.Load())

		_, err = Test(t.Context(), 1, RoleChat)
		require.ErrorIs(t, err, ErrTestRateLimited)
		_, err = Test(t.Context(), 1, RoleEmbedding)
		require.Error(t, err, "no embedding provider")
	})

	t.Run("anthropic", func(t *testing.T) {
		ctx := reset(t)
		allowLoopback(t)
		srv, _ := probeServer(t, func(r *http.Request) {
			assert.Equal(t, "/v1/models", r.URL.Path)
			assert.Equal(t, testKey, r.Header.Get("x-api-key"))
			assert.NotEmpty(t, r.Header.Get("anthropic-version"))
			assert.Empty(t, r.Header.Get("Authorization"))
		})
		_, err := Save(ctx, plainHTTPLoopback(chat("anthropic", srv.URL, "claude", testKey)))
		require.NoError(t, err)
		res, err := Test(t.Context(), 1, RoleChat)
		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, res.Status)
	})

	t.Run("redirect not followed", func(t *testing.T) {
		ctx := reset(t)
		allowLoopback(t)
		other, hits := probeServer(t, func(r *http.Request) {})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(srv.Close)
		_, err := Save(ctx, plainHTTPLoopback(chat("openai", srv.URL+"/v1", "gpt", testKey)))
		require.NoError(t, err)
		res, err := Test(t.Context(), 1, RoleChat)
		require.NoError(t, err)
		assert.Equal(t, "redirect refused", res.Error)
		assert.Zero(t, hits.Load(), "the key never follows a redirect")
	})

	t.Run("status and limits", func(t *testing.T) {
		ctx := reset(t)
		allowLoopback(t)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("provider error text with 10.1.2.3"))
		}))
		t.Cleanup(srv.Close)
		_, err := Save(ctx, chat("openai", srv.URL+"/v1", "gpt", ""))
		require.NoError(t, err)
		res, err := Test(t.Context(), 1, RoleChat)
		require.NoError(t, err)
		assert.Equal(t, TestResult{Status: http.StatusUnauthorized, Error: "status 4xx"}, res)
	})

	t.Run("timeout", func(t *testing.T) {
		ctx := reset(t)
		allowLoopback(t)
		defer test.MockVariableValue(&headerTimeout, 50*time.Millisecond)()
		defer test.MockVariableValue(&shared.c, nil)() // the client is built once, with the timeout of that moment
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(release) })
		_, err := Save(ctx, chat("openai", srv.URL+"/v1", "gpt", ""))
		require.NoError(t, err)
		res, err := Test(t.Context(), 1, RoleChat)
		require.NoError(t, err)
		assert.Equal(t, "timeout", res.Error)
	})

	t.Run("dial check", func(t *testing.T) {
		ctx := reset(t)
		defer test.MockVariableValue(&setting.AppURL, "https://forge.example/")()
		defer test.MockVariableValue(&setting.Domain, "forge.example")()
		srv, hits := probeServer(t, func(r *http.Request) {})
		// saved while loopback was allowed, then the policy is back to external: the dial refuses it
		func() {
			defer test.MockVariableValue(&setting.Webhook.AllowedHostList, "loopback")()
			_, err := Save(ctx, chat("openai", strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)+"/v1", "gpt", ""))
			require.NoError(t, err)
		}()
		res, err := Test(t.Context(), 1, RoleChat)
		require.NoError(t, err)
		assert.Equal(t, "connection failed", res.Error)
		assert.Zero(t, hits.Load())
	})
}

// The acknowledgement is of the providers' terms, so it doesn't outlive a change of provider.
func TestRetentionAcknowledgementFollowsProvider(t *testing.T) {
	ctx := reset(t)
	in := chat("openai", "https://llm.example/v1", "gpt", testKey)
	in.Enabled, in.RetentionAcknowledged = new(true), new(true)
	_, err := Save(ctx, in)
	require.NoError(t, err)

	// another model of the same provider keeps it
	s, err := Save(ctx, chat("openai", "https://llm.example/v1", "gpt-2", ""))
	require.NoError(t, err)
	assert.True(t, s.RetentionAcknowledged)
	raw := storedRaw(t)

	// a new base URL or type clears it, so AI stays on only with a new acknowledgement
	for name, in := range map[string]Input{
		"base URL":  chat("openai", "https://other.example/v1", "gpt-2", testKey),
		"type":      chat("anthropic", "https://llm.example/v1", "gpt-2", testKey),
		"embedding": {Embedding: ProviderInput{Type: new("openai"), BaseURL: new("https://embed.example/v1"), Model: new("e")}},
	} {
		_, err = Save(ctx, in)
		require.ErrorIs(t, err, util.ErrInvalidArgument, name)
		assert.Equal(t, raw, storedRaw(t), name)
	}

	// ticked again in the same request
	in = chat("anthropic", "https://llm.example/v1", "gpt-2", testKey)
	in.RetentionAcknowledged = new(true)
	s, err = Save(ctx, in)
	require.NoError(t, err)
	assert.True(t, s.RetentionAcknowledged)
	assert.True(t, s.Enabled)

	// turned off with the change: saved, no longer acknowledged, and the audit entry says so
	in = chat("openai", "https://other.example/v1", "gpt-2", testKey)
	in.Enabled = new(false)
	s, err = Save(ctx, in)
	require.NoError(t, err)
	assert.False(t, s.RetentionAcknowledged)
	es := entries(t, "admin.ai.settings_changed")
	assert.Contains(t, es[len(es)-1].Data, `"retention_acknowledged"`)
	_, err = Save(ctx, Input{Enabled: new(true)})
	require.ErrorIs(t, err, util.ErrInvalidArgument)
	s, err = Save(ctx, Input{Enabled: new(true), RetentionAcknowledged: new(true)})
	require.NoError(t, err)
	assert.True(t, s.Enabled)
}

// A stored value that can't be read doesn't lock the admin out of saving a new one.
func TestSaveOverUnparsableRow(t *testing.T) {
	ctx := reset(t)
	require.NoError(t, system_model.SetSettings(t.Context(), map[string]string{setting.Config().AI.DynKey(): "{not json"}))
	s, err := Save(ctx, chat("openai", "", "gpt", testKey))
	require.NoError(t, err)
	assert.Equal(t, "gpt", s.Chat.Model)
	assert.Contains(t, storedRaw(t), `"model":"gpt"`)
}

// Every request goes through one client, so connections are reused and none is left behind.
func TestClientReuse(t *testing.T) {
	allowLoopback(t)
	var conns atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) }))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	for range 3 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
		require.NoError(t, err)
		resp, err := do(req)
		require.NoError(t, err)
		_, err = readLimited(resp.Body, 16)
		require.NoError(t, err)
		resp.Body.Close()
	}
	assert.EqualValues(t, 1, conns.Load())

	c := client()
	assert.Same(t, c, client())
	assert.Equal(t, 90*time.Second, c.Transport.(*http.Transport).IdleConnTimeout)
	assert.Nil(t, c.Transport.(*http.Transport).Proxy)
	defer test.MockVariableValue(&setting.Webhook.AllowedHostList, "external")()
	assert.NotSame(t, c, client(), "another host policy, another dial check")
}

// Plain http without a key is checked by the dial like every other request.
func TestPlainHTTPDialPolicy(t *testing.T) {
	defer test.MockVariableValue(&setting.Webhook.AllowedHostList, "external")()
	srv, hits := probeServer(t, func(r *http.Request) {})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/models", nil)
	require.NoError(t, err)
	_, err = do(req)
	require.Error(t, err)
	assert.Zero(t, hits.Load())
}

func TestAcquireReleasesItsOwnSlot(t *testing.T) {
	old := make(chan struct{}, 1)
	restore := test.MockVariableValue(&aiSlots, old)
	_, release, err := acquire(t.Context(), 9)
	require.NoError(t, err)
	restore()
	next := make(chan struct{}, 1)
	next <- struct{}{}
	defer test.MockVariableValue(&aiSlots, next)()
	release()
	assert.Empty(t, old, "the slot that was taken is the one given back")
	assert.Len(t, next, 1)
}

func TestAcquire(t *testing.T) {
	var releases []func()
	for range MaxUserStreams {
		_, release, err := acquire(t.Context(), 7)
		require.NoError(t, err)
		releases = append(releases, release)
	}
	_, _, err := acquire(t.Context(), 7)
	require.ErrorIs(t, err, ErrBusy, "a user has at most MaxUserStreams requests open")
	_, release, err := acquire(t.Context(), 8)
	require.NoError(t, err, "another user is not affected")
	release()
	releases[0]()
	_, release, err = acquire(t.Context(), 7)
	require.NoError(t, err)
	release()
	releases[1]()

	// the process cap: with every slot taken, a request waits slotWait and answers busy
	defer test.MockVariableValue(&slotWait, 10*time.Millisecond)()
	defer test.MockVariableValue(&aiSlots, make(chan struct{}, 1))()
	_, release, err = acquire(t.Context(), 1)
	require.NoError(t, err)
	_, _, err = acquire(t.Context(), 2)
	require.ErrorIs(t, err, ErrBusy)
	release()
}

func TestReadLimited(t *testing.T) {
	b, err := readLimited(strings.NewReader("12345"), 5)
	require.NoError(t, err)
	assert.Equal(t, "12345", string(b))
	_, err = readLimited(strings.NewReader("123456"), 5)
	require.Error(t, err)
}
