// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package ai

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"forgejo.org/modules/ai"
	"forgejo.org/modules/json"
	"forgejo.org/modules/secret"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const providerSecretText = "provider-error-text-10.9.8.7"

// stateFor is a stored state with one provider of typ at url, its key encrypted, loopback over http allowed.
func stateFor(t *testing.T, role, typ, url string) setting.AIState {
	t.Helper()
	allowLoopback(t)
	t.Cleanup(test.MockVariableValue(&setting.SecretKey, "ai-provider-test-secret-key"))
	enc, err := secret.EncryptSecret(setting.SecretKey, testKey)
	require.NoError(t, err)
	s := setting.AIState{PlainHTTPHosts: []string{"127.0.0.1"}}
	*provider(&s, role) = setting.AIProvider{Type: typ, BaseURL: url, Model: "test-model", KeyEnc: enc}
	return s
}

// sseServer answers with the given raw SSE body and records the request.
func sseServer(t *testing.T, body string) (*httptest.Server, *[]byte, *http.Header) {
	t.Helper()
	var got []byte
	var hdr http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		hdr = r.Header.Clone()
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &got, &hdr
}

func runChat(t *testing.T, s setting.AIState, req *ai.ChatRequest) (string, *ai.ChatResult, error) {
	t.Helper()
	p, err := chatProvider(s)
	require.NoError(t, err)
	var b strings.Builder
	res, err := p.Chat(t.Context(), req, func(d string) error { b.WriteString(d); return nil })
	return b.String(), res, err
}

const openAIStream = `data: {"choices":[{"delta":{"role":"assistant"}}]}

: keep-alive

data: {"choices":[{"delta":{"content":"Webhook URLs are "}}]}

data: {"choices":[{"delta":{"content":"checked in [1]."}}]}

data: {"choices":[],"usage":{"prompt_tokens":120,"completion_tokens":9}}

data: [DONE]

`

func TestOpenAIChat(t *testing.T) {
	srv, got, hdr := sseServer(t, openAIStream)
	s := stateFor(t, RoleChat, "openai", srv.URL+"/v1")
	answer, res, err := runChat(t, s, &ai.ChatRequest{
		System: "Answer from the documents.", Messages: []ai.Message{{Role: ai.RoleUser, Text: "where are webhook URLs checked?"}},
		Documents: []ai.Document{{ID: "1", Title: "services/webhook/deliver.go", Text: "func check()"}}, MaxOutputTokens: 200,
	})
	require.NoError(t, err)
	assert.Equal(t, "Webhook URLs are checked in [1].", answer)
	assert.Equal(t, ai.Usage{InputTokens: 120, OutputTokens: 9}, res.Usage)
	assert.Equal(t, "Bearer "+testKey, hdr.Get("Authorization"))

	var body struct {
		Model     string `json:"model"`
		Stream    bool   `json:"stream"`
		MaxTokens int    `json:"max_tokens"`
		Messages  []struct{ Role, Content string }
	}
	require.NoError(t, json.Unmarshal(*got, &body))
	assert.Equal(t, "test-model", body.Model)
	assert.True(t, body.Stream)
	assert.Equal(t, 200, body.MaxTokens)
	require.Len(t, body.Messages, 2)
	assert.Equal(t, "system", body.Messages[0].Role)
	assert.Contains(t, body.Messages[0].Content, `<document id="1" title="services/webhook/deliver.go">`)
	assert.Equal(t, "user", body.Messages[1].Role)
}

func TestAnthropicChat(t *testing.T) {
	stream := `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":55,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: ping
data: {"type":"ping"}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"In the "}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hook."}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}

event: message_stop
data: {"type":"message_stop"}

`
	srv, got, hdr := sseServer(t, stream)
	s := stateFor(t, RoleChat, "anthropic", srv.URL)
	answer, res, err := runChat(t, s, &ai.ChatRequest{System: "sys", Messages: []ai.Message{{Role: ai.RoleUser, Text: "q"}}})
	require.NoError(t, err)
	assert.Equal(t, "In the hook.", answer)
	assert.Equal(t, ai.Usage{InputTokens: 55, OutputTokens: 4}, res.Usage)
	assert.Equal(t, testKey, hdr.Get("x-api-key"))
	assert.Empty(t, hdr.Get("Authorization"))
	var body map[string]any
	require.NoError(t, json.Unmarshal(*got, &body))
	assert.Equal(t, "sys", body["system"])
	assert.EqualValues(t, 1024, body["max_tokens"])

	_, err = embeddingProvider(stateFor(t, RoleEmbedding, "anthropic", srv.URL))
	require.ErrorIs(t, err, errInvalidConfig, "Anthropic has no embeddings")
}

func TestChatStreamFailures(t *testing.T) {
	for name, c := range map[string]struct {
		typ, body string
		want      error
	}{
		"malformed JSON":         {"openai", "data: {not json\n\n", errMalformed},
		"ended without DONE":     {"openai", "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n", errStreamEnded},
		"empty answer":           {"openai", "", errStreamEnded},
		"anthropic event names":  {"anthropic", "event: message_stop\ndata: {\"type\":\"message_start\"}\n\n", errMalformed},
		"anthropic no stop":      {"anthropic", "event: message_start\ndata: {\"type\":\"message_start\"}\n\n", errStreamEnded},
		"line too long":          {"openai", "data: " + strings.Repeat("x", 300<<10) + "\n\n", errTooLong},
		"anthropic error event":  {"anthropic", "event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"" + providerSecretText + "\"}}\n\n", &ProviderError{}},
		"answer over the limit":  {"openai", strings.Repeat("data: {\"choices\":[{\"delta\":{\"content\":\"0123456789\"}}]}\n\n", 20) + "data: [DONE]\n\n", errTooLong},
		"stream over the limit":  {"openai", strings.Repeat(": padding padding padding padding\n", 400), errTooLong},
		"anthropic bad delta":    {"anthropic", "event: content_block_delta\ndata: [1,2]\n\n", errMalformed},
		"openai non-object data": {"openai", "data: 42\n\n", errMalformed},
	} {
		t.Run(name, func(t *testing.T) {
			defer test.MockVariableValue(&maxAnswerBytes, 100)()
			defer test.MockVariableValue(&maxStreamBytes, int64(8<<10))()
			srv, _, _ := sseServer(t, c.body)
			base := srv.URL
			if c.typ == "openai" {
				base += "/v1"
			}
			_, _, err := runChat(t, stateFor(t, RoleChat, c.typ, base), &ai.ChatRequest{Messages: []ai.Message{{Role: ai.RoleUser, Text: "q"}}})
			require.Error(t, err)
			if _, ok := c.want.(*ProviderError); ok {
				require.ErrorAs(t, err, new(*ProviderError))
			} else {
				require.ErrorIs(t, err, c.want)
			}
			assert.NotContains(t, err.Error(), providerSecretText)
		})
	}
}

func TestChatStalledStream(t *testing.T) {
	defer test.MockVariableValue(&streamIdle, 100*time.Millisecond)()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-release
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	start := time.Now()
	answer, _, err := runChat(t, stateFor(t, RoleChat, "openai", srv.URL+"/v1"), &ai.ChatRequest{})
	require.ErrorIs(t, err, errStalled)
	assert.Equal(t, "partial", answer)
	assert.Less(t, time.Since(start), 5*time.Second)

	// the whole stream has a time limit too, even if bytes keep coming
	defer test.MockVariableValue(&streamTotal, 300*time.Millisecond)()
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for {
			if _, err := io.WriteString(w, ": tick\n"); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}))
	t.Cleanup(srv2.Close)
	_, _, err = runChat(t, stateFor(t, RoleChat, "openai", srv2.URL+"/v1"), &ai.ChatRequest{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestProviderErrorsAndPolicy(t *testing.T) {
	t.Run("error status, body not echoed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"`+providerSecretText+`"}}`)
		}))
		t.Cleanup(srv.Close)
		for _, typ := range []string{"openai", "anthropic"} {
			_, _, err := runChat(t, stateFor(t, RoleChat, typ, srv.URL), &ai.ChatRequest{})
			var pe *ProviderError
			require.ErrorAs(t, err, &pe)
			assert.Equal(t, http.StatusTooManyRequests, pe.Status)
			assert.Equal(t, "the provider answered with status 4xx", err.Error())
		}
		p, err := embeddingProvider(stateFor(t, RoleEmbedding, "openai", srv.URL))
		require.NoError(t, err)
		_, err = p.Embed(t.Context(), []string{"x"}, ai.EmbedDocument)
		require.ErrorAs(t, err, new(*ProviderError))
		assert.NotContains(t, err.Error(), providerSecretText)
	})

	t.Run("redirect not followed", func(t *testing.T) {
		var hits atomic.Int32
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
		t.Cleanup(other.Close)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		t.Cleanup(srv.Close)
		_, _, err := runChat(t, stateFor(t, RoleChat, "openai", srv.URL+"/v1"), &ai.ChatRequest{})
		require.ErrorIs(t, err, errRedirect)
		p, err := embeddingProvider(stateFor(t, RoleEmbedding, "openai", srv.URL+"/v1"))
		require.NoError(t, err)
		_, err = p.Embed(t.Context(), []string{"x"}, ai.EmbedDocument)
		require.ErrorIs(t, err, errRedirect)
		assert.Zero(t, hits.Load(), "the key never follows a redirect")
	})

	t.Run("key over plain http refused", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
		t.Cleanup(srv.Close)
		// a state stored some other way than Save: the provider checks it again before any request
		s := stateFor(t, RoleChat, "openai", srv.URL+"/v1")
		s.PlainHTTPHosts = nil
		_, err := chatProvider(s)
		require.ErrorIs(t, err, errInvalidConfig)
		s = stateFor(t, RoleEmbedding, "openai", srv.URL+"/v1")
		s.PlainHTTPHosts = nil
		_, err = embeddingProvider(s)
		require.ErrorIs(t, err, errInvalidConfig)
		assert.Zero(t, hits.Load())
	})

	t.Run("dial check", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
		t.Cleanup(srv.Close)
		s := stateFor(t, RoleChat, "openai", srv.URL+"/v1")
		defer test.MockVariableValue(&setting.Webhook.AllowedHostList, "external")()
		_, _, err := runChat(t, s, &ai.ChatRequest{})
		require.Error(t, err)
		assert.Zero(t, hits.Load())
	})

	t.Run("fake", func(t *testing.T) {
		defer test.MockVariableValue(&setting.IsInTesting, true)()
		s := stateFor(t, RoleChat, "fake", "https://fake.invalid")
		answer, _, err := runChat(t, s, &ai.ChatRequest{})
		require.NoError(t, err)
		assert.Equal(t, "fake answer", answer)
	})
}

func TestOpenAIEmbed(t *testing.T) {
	var got map[string]any
	var answer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/embeddings", r.URL.Path)
		assert.Equal(t, "Bearer "+testKey, r.Header.Get("Authorization"))
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	p, err := embeddingProvider(stateFor(t, RoleEmbedding, "openai", srv.URL+"/v1"))
	require.NoError(t, err)

	answer = `{"data":[{"index":1,"embedding":[0.5,0.5,0]},{"index":0,"embedding":[1,0,0]}],"usage":{"prompt_tokens":7,"total_tokens":7}}`
	res, err := p.Embed(t.Context(), []string{"a", "b"}, ai.EmbedDocument)
	require.NoError(t, err)
	assert.Equal(t, [][]float32{{1, 0, 0}, {0.5, 0.5, 0}}, res.Vectors, "ordered by index")
	assert.Equal(t, 7, res.Usage.InputTokens)
	assert.Equal(t, 3, p.Dimensions())
	assert.Equal(t, "openai/test-model/3", p.ModelID())
	assert.Equal(t, "test-model", got["model"])
	assert.Equal(t, []any{"a", "b"}, got["input"])

	for name, bad := range map[string]string{
		"not JSON":           `{`,
		"too few vectors":    `{"data":[{"index":0,"embedding":[1]}]}`,
		"index twice":        `{"data":[{"index":0,"embedding":[1]},{"index":0,"embedding":[1]}]}`,
		"index out of range": `{"data":[{"index":0,"embedding":[1]},{"index":2,"embedding":[1]}]}`,
		"lengths differ":     `{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[1,2]}]}`,
		"empty vectors":      `{"data":[{"index":0,"embedding":[]},{"index":1,"embedding":[]}]}`,
	} {
		answer = bad
		_, err := p.Embed(t.Context(), []string{"a", "b"}, ai.EmbedDocument)
		require.ErrorIs(t, err, errMalformed, name)
	}

	answer = `{"data":[{"index":0,"embedding":[` + strings.Repeat("0.123456789,", 40000) + `1]}]}`
	_, err = p.Embed(t.Context(), []string{"a"}, ai.EmbedDocument)
	require.ErrorIs(t, err, errTooLong, "an over-long answer is not read in full")

	_, err = p.Embed(t.Context(), nil, ai.EmbedDocument)
	require.Error(t, err)
	_, err = p.Embed(t.Context(), make([]string, maxEmbedBatch+1), ai.EmbedDocument)
	require.Error(t, err)
	assert.Equal(t, fmt.Sprintf("an embedding request takes 1 to %d texts", maxEmbedBatch), err.Error())
}
