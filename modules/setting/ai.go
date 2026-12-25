// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"errors"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// The kinds of AI provider.
const (
	AIProviderOpenAI    = "openai"    // an OpenAI-compatible API: OpenAI, LiteLLM, Ollama, vLLM
	AIProviderAnthropic = "anthropic" // the Anthropic Messages API (chat only)
	AIProviderFake      = "fake"      // tests only
)

// AIMaxPlainHTTPHosts caps the hosts a key may be sent to over plain http.
const AIMaxPlainHTTPHosts = 20

var (
	aiModelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,127}$`)
	aiHostRe  = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
)

// AIProvider is one provider the instance sends requests to. KeyEnc is encrypted with the secret key.
type AIProvider struct {
	Type    string `json:"type"`
	BaseURL string `json:"base_url"`
	Model   string `json:"model"`
	KeyEnc  string `json:"key_enc,omitempty"`
}

// AIState is the AI settings, stored as JSON in the "ai.providers" system setting.
type AIState struct {
	Enabled   bool       `json:"enabled"`
	Chat      AIProvider `json:"chat"`
	Embedding AIProvider `json:"embedding"`
	// PlainHTTPHosts are the host names (or addresses) a key may be sent to over plain http.
	PlainHTTPHosts []string `json:"plain_http_hosts,omitempty"`
	// RetentionAcknowledged is the admin's acknowledgement of the providers' data-retention and training terms.
	RetentionAcknowledged bool `json:"retention_acknowledged"`
}

// AIProviderTypes returns the provider types the admin can choose.
func AIProviderTypes() []string {
	types := []string{AIProviderOpenAI, AIProviderAnthropic}
	if IsInTesting {
		types = append(types, AIProviderFake)
	}
	return types
}

// AIDefaultBaseURL is the base URL used when the admin leaves it empty.
func AIDefaultBaseURL(providerType string) string {
	switch providerType {
	case AIProviderOpenAI:
		return "https://api.openai.com/v1"
	case AIProviderAnthropic:
		return "https://api.anthropic.com"
	}
	return ""
}

// Configured reports whether a provider is set.
func (p AIProvider) Configured() bool { return p.Type != "" }

// ParseAIBaseURL parses a base URL: http or https, a host, no user info, query or fragment.
func ParseAIBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("the base URL is not a valid http or https URL")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, errors.New("the base URL must start with http:// or https://")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("the base URL must not hold user info, a query or a fragment")
	}
	return u, nil
}

// ValidAIHost reports whether h is a lowercase host name or an IP address.
func ValidAIHost(h string) bool {
	return net.ParseIP(h) != nil || aiHostRe.MatchString(h)
}

// Validate checks a provider for its role ("chat" or "embedding").
func (p AIProvider) Validate(role string, plainHTTPHosts []string) error {
	if !p.Configured() {
		return nil
	}
	if !slices.Contains(AIProviderTypes(), p.Type) {
		return errors.New("unknown provider type")
	}
	if role == "embedding" && p.Type == AIProviderAnthropic {
		return errors.New("this provider has no embeddings")
	}
	if !aiModelRe.MatchString(p.Model) {
		return errors.New("the model must be 1 to 128 letters, digits or ._:/@+-")
	}
	// the model can end up in a request path
	if segments := strings.Split(p.Model, "/"); slices.Contains(segments, "..") || slices.Contains(segments, ".") {
		return errors.New("the model must not hold a . or .. path segment")
	}
	u, err := ParseAIBaseURL(p.BaseURL)
	if err != nil {
		return err
	}
	if u.Scheme == "http" && p.KeyEnc != "" && !slices.Contains(plainHTTPHosts, strings.ToLower(u.Hostname())) {
		return errors.New("a key is sent over plain http only to a host listed in the plain http hosts")
	}
	return nil
}

// Validate checks the settings.
func (s AIState) Validate() error {
	if len(s.PlainHTTPHosts) > AIMaxPlainHTTPHosts {
		return errors.New("too many plain http hosts")
	}
	for _, h := range s.PlainHTTPHosts {
		if !ValidAIHost(h) {
			return errors.New("a plain http host must be a lowercase host name or an IP address")
		}
	}
	if err := s.Chat.Validate("chat", s.PlainHTTPHosts); err != nil {
		return err
	}
	if err := s.Embedding.Validate("embedding", s.PlainHTTPHosts); err != nil {
		return err
	}
	if s.Enabled && !s.Chat.Configured() && !s.Embedding.Configured() {
		return errors.New("AI can be turned on only with a provider")
	}
	if s.Enabled && !s.RetentionAcknowledged {
		return errors.New("AI can be turned on only after the data-retention terms are acknowledged")
	}
	return nil
}
