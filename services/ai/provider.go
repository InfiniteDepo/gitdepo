// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package ai

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"forgejo.org/modules/ai"
	"forgejo.org/modules/setting"
)

// providerConfig is a stored provider with its key decrypted, checked again before every use.
type providerConfig struct {
	setting.AIProvider
	key string
}

// newProviderConfig checks the stored provider of role (the rules of Save, so a stored value written some other way
// can't send a key over plain http) and decrypts its key.
func newProviderConfig(s setting.AIState, role string) (*providerConfig, error) {
	p := *provider(&s, role)
	if !p.Configured() {
		return nil, errors.New("no provider is configured")
	}
	if err := p.Validate(role, s.PlainHTTPHosts); err != nil {
		return nil, errInvalidConfig
	}
	k, err := key(p)
	if err != nil {
		return nil, errInvalidConfig
	}
	return &providerConfig{AIProvider: p, key: k}, nil
}

// url is the provider's base URL with path appended.
func (p *providerConfig) url(path string) (string, error) {
	u, err := joinURL(p.BaseURL, path)
	if err != nil {
		return "", errInvalidConfig
	}
	return u, nil
}

// authorize sets the provider's authentication headers.
func (p *providerConfig) authorize(req *http.Request) {
	switch {
	case p.Type == setting.AIProviderAnthropic:
		req.Header.Set("anthropic-version", "2023-06-01")
		if p.key != "" {
			req.Header.Set("x-api-key", p.key)
		}
	case p.key != "":
		req.Header.Set("Authorization", "Bearer "+p.key)
	}
}

// chatProvider is the provider that answers chat requests.
func chatProvider(s setting.AIState) (ai.ChatProvider, error) {
	p, err := newProviderConfig(s, RoleChat)
	if err != nil {
		return nil, err
	}
	switch p.Type {
	case setting.AIProviderOpenAI:
		return &openAIProvider{p}, nil
	case setting.AIProviderAnthropic:
		return &anthropicProvider{p}, nil
	case setting.AIProviderFake:
		return &ai.Fake{}, nil
	}
	return nil, errInvalidConfig
}

// embeddingProvider is the provider that embeds texts.
func embeddingProvider(s setting.AIState) (ai.EmbeddingProvider, error) {
	p, err := newProviderConfig(s, RoleEmbedding)
	if err != nil {
		return nil, err
	}
	switch p.Type {
	case setting.AIProviderOpenAI:
		return &openAIProvider{p}, nil
	case setting.AIProviderFake:
		return &ai.Fake{}, nil
	}
	return nil, errInvalidConfig
}

// systemPrompt is the system text with the documents appended, each in a tag that names its citation key.
func systemPrompt(req *ai.ChatRequest) string {
	if len(req.Documents) == 0 {
		return req.System
	}
	var b strings.Builder
	b.WriteString(req.System)
	for _, d := range req.Documents {
		fmt.Fprintf(&b, "\n\n<document id=%q title=%q>\n%s\n</document>", d.ID, d.Title, d.Text)
	}
	return b.String()
}

// maxOutput is the request's output cap, 1024 tokens when unset.
func maxOutput(req *ai.ChatRequest) int {
	if req.MaxOutputTokens > 0 {
		return req.MaxOutputTokens
	}
	return 1024
}

var (
	_ ai.ChatProvider      = (*openAIProvider)(nil)
	_ ai.EmbeddingProvider = (*openAIProvider)(nil)
	_ ai.ChatProvider      = (*anthropicProvider)(nil)
)
