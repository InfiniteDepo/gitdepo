// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package ai

import (
	"context"

	"forgejo.org/modules/ai"
)

// anthropicProvider talks to the Anthropic Messages API (chat only).
type anthropicProvider struct {
	p *providerConfig
}

type anthropicUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// Chat streams a message: message_start carries the input tokens, content_block_delta the text, message_delta the
// output tokens, message_stop the end; an error event fails the request.
func (a *anthropicProvider) Chat(ctx context.Context, req *ai.ChatRequest, onDelta func(string) error) (*ai.ChatResult, error) {
	url, err := a.p.url("v1/messages")
	if err != nil {
		return nil, err
	}
	type message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	messages := make([]message, 0, len(req.Messages))
	for _, m := range req.Messages {
		messages = append(messages, message{string(m.Role), m.Text})
	}
	body := map[string]any{"model": a.p.Model, "max_tokens": maxOutput(req), "messages": messages, "stream": true}
	if sys := systemPrompt(req); sys != "" {
		body["system"] = sys
	}
	res := &ai.ChatResult{}
	err = streamChat(ctx, a.p, url, body, onDelta, func(event, data string, emit func(string) error) (bool, error) {
		var ev struct {
			Type    string `json:"type"`
			Message struct {
				Usage anthropicUsage `json:"usage"`
			} `json:"message"`
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
			Usage *anthropicUsage `json:"usage"`
		}
		if err := decodeEvent(data, &ev); err != nil {
			return false, err
		}
		if event != "" && event != ev.Type {
			return false, errMalformed
		}
		switch ev.Type {
		case "message_start":
			res.Usage.InputTokens = ev.Message.Usage.InputTokens
		case "content_block_delta":
			if ev.Delta.Type == "text_delta" && ev.Delta.Text != "" {
				return false, emit(ev.Delta.Text)
			}
		case "message_delta":
			if ev.Usage != nil {
				res.Usage.OutputTokens = ev.Usage.OutputTokens
			}
		case "message_stop":
			return true, nil
		case "error":
			// the error's text is the provider's: dropped like an error body
			return false, &ProviderError{Status: 500}
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}
