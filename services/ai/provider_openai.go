// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package ai

import (
	"context"
	"fmt"
	"sync/atomic"

	"forgejo.org/modules/ai"
	"forgejo.org/modules/json"
)

// maxEmbedBatch is the most texts one embedding request carries.
const maxEmbedBatch = 64

// openAIProvider talks to an OpenAI-compatible API (/chat/completions, /embeddings), which OpenAI, LiteLLM, Ollama
// and vLLM serve.
type openAIProvider struct {
	p *providerConfig
}

// dims is the vector length the embedding model returned last (0 before its first answer).
var dims atomic.Int64

type openAIMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type openAIUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
}

// Chat streams a chat completion; the token counts come in the last chunk (stream_options.include_usage).
func (o *openAIProvider) Chat(ctx context.Context, req *ai.ChatRequest, onDelta func(string) error) (*ai.ChatResult, error) {
	url, err := o.p.url("chat/completions")
	if err != nil {
		return nil, err
	}
	messages := []openAIMessage{}
	if sys := systemPrompt(req); sys != "" {
		messages = append(messages, openAIMessage{"system", sys})
	}
	for _, m := range req.Messages {
		messages = append(messages, openAIMessage{string(m.Role), m.Text})
	}
	body := map[string]any{
		"model": o.p.Model, "messages": messages, "max_tokens": maxOutput(req), "stream": true,
		"stream_options": map[string]any{"include_usage": true},
	}
	res := &ai.ChatResult{}
	err = streamChat(ctx, o.p, url, body, onDelta, func(_, data string, emit func(string) error) (bool, error) {
		if data == "[DONE]" {
			return true, nil
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content *string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *openAIUsage `json:"usage"`
		}
		if err := decodeEvent(data, &chunk); err != nil {
			return false, err
		}
		if chunk.Usage != nil {
			res.Usage = ai.Usage{InputTokens: chunk.Usage.PromptTokens, OutputTokens: chunk.Usage.CompletionTokens}
		}
		for _, c := range chunk.Choices {
			if c.Delta.Content != nil && *c.Delta.Content != "" {
				if err := emit(*c.Delta.Content); err != nil {
					return false, err
				}
			}
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// Embed embeds the inputs in one request; every vector must have the same length.
func (o *openAIProvider) Embed(ctx context.Context, inputs []string, _ ai.EmbedKind) (*ai.EmbedResult, error) {
	if len(inputs) == 0 || len(inputs) > maxEmbedBatch {
		return nil, fmt.Errorf("an embedding request takes 1 to %d texts", maxEmbedBatch)
	}
	url, err := o.p.url("embeddings")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, embedTotal)
	defer cancel()
	resp, err := postJSON(ctx, o.p, url, map[string]any{"model": o.p.Model, "input": inputs})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// a vector of 8,192 floats is at most ~200 KiB as JSON
	b, err := readLimited(resp.Body, int64(len(inputs))*(256<<10)+(64<<10))
	if err != nil {
		return nil, errTooLong
	}
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
		Usage openAIUsage `json:"usage"`
	}
	if err := json.Unmarshal(b, &out); err != nil || len(out.Data) != len(inputs) {
		return nil, errMalformed
	}
	res := &ai.EmbedResult{Vectors: make([][]float32, len(inputs)), Usage: ai.Usage{InputTokens: out.Usage.PromptTokens}}
	n := len(out.Data[0].Embedding)
	for _, d := range out.Data {
		if d.Index < 0 || d.Index >= len(inputs) || res.Vectors[d.Index] != nil || len(d.Embedding) != n || n == 0 {
			return nil, errMalformed
		}
		res.Vectors[d.Index] = d.Embedding
	}
	dims.Store(int64(n))
	return res, nil
}

// Dimensions is the vector length of the model's last answer.
func (o *openAIProvider) Dimensions() int { return int(dims.Load()) }

// ModelID names provider, model and vector length.
func (o *openAIProvider) ModelID() string {
	return fmt.Sprintf("openai/%s/%d", o.p.Model, o.Dimensions())
}
