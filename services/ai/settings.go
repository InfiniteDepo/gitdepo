// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package ai

import (
	"context"
	"errors"
	"slices"
	"strings"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	system_model "forgejo.org/models/system"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	"forgejo.org/modules/secret"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/setting/config"
	"forgejo.org/modules/util"
)

// Roles are the providers an instance has: one for chat, one for embeddings.
const (
	RoleChat      = "chat"
	RoleEmbedding = "embedding"
)

// LoadFresh reads the stored settings past the cache, and drops the cached settings of the whole process to do so:
// it is for the admin page and the test request. Runtime callers read setting.Config().AI.Value(ctx).
func LoadFresh(ctx context.Context) setting.AIState {
	if g := config.GetDynGetter(); g != nil {
		g.InvalidateCache()
	}
	return setting.Config().AI.Value(ctx)
}

func provider(s *setting.AIState, role string) *setting.AIProvider {
	if role == RoleEmbedding {
		return &s.Embedding
	}
	return &s.Chat
}

// key decrypts a provider's key and registers it for redaction, so it never shows in a log.
func key(p setting.AIProvider) (string, error) {
	if p.KeyEnc == "" {
		return "", nil
	}
	k, err := secret.DecryptSecret(setting.SecretKey, p.KeyEnc)
	if err != nil {
		return "", errors.New("the key can't be decrypted")
	}
	log.RegisterSecret(k)
	return k, nil
}

// validKey accepts 8 bytes to 1 KiB without control characters: every key is registered for redaction, and a short
// one would mask itself all over the logs.
func validKey(v string) bool {
	return len(v) >= 8 && len(v) <= 1024 && !strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

// ProviderInput holds the fields of a provider to set; nil fields are kept. An empty Key keeps the stored key.
type ProviderInput struct {
	Type, BaseURL, Model, Key *string
	ClearKey                  bool
}

// Input holds the settings to set; nil fields are kept.
type Input struct {
	Enabled, RetentionAcknowledged *bool
	PlainHTTPHosts                 *[]string
	Chat, Embedding                ProviderInput
}

// Save changes the settings. It reads the stored ones with their row locked, writes them back and records the change
// in one transaction, so two saves at once can't undo each other and no change goes unaudited.
func Save(ctx context.Context, in Input) (setting.AIState, error) {
	var next setting.AIState
	err := db.WithTx(ctx, func(ctx context.Context) error {
		stored, err := lockedState(ctx)
		if err != nil {
			return err
		}
		next = stored
		next.PlainHTTPHosts = slices.Clone(stored.PlainHTTPHosts)
		if in.Enabled != nil {
			next.Enabled = *in.Enabled
		}
		if in.RetentionAcknowledged != nil {
			next.RetentionAcknowledged = *in.RetentionAcknowledged
		}
		if in.PlainHTTPHosts != nil {
			next.PlainHTTPHosts = nil
			for _, h := range *in.PlainHTTPHosts {
				if h = strings.ToLower(strings.TrimSpace(h)); h != "" && !slices.Contains(next.PlainHTTPHosts, h) {
					next.PlainHTTPHosts = append(next.PlainHTTPHosts, h)
				}
			}
		}
		for _, role := range []string{RoleChat, RoleEmbedding} {
			pin := in.Chat
			if role == RoleEmbedding {
				pin = in.Embedding
			}
			p := provider(&next, role)
			if err := setProvider(p, pin); err != nil {
				return err
			}
			// the acknowledgement is of the providers' terms: another provider needs it again, in this request
			if old := provider(&stored, role); (p.Type != old.Type || p.BaseURL != old.BaseURL) && (in.RetentionAcknowledged == nil || !*in.RetentionAcknowledged) {
				next.RetentionAcknowledged = false
			}
		}
		if err := next.Validate(); err != nil {
			return util.NewInvalidArgumentErrorf("%v", err)
		}
		for _, role := range []string{RoleChat, RoleEmbedding} {
			if p := provider(&next, role); p.Configured() && p.Type != setting.AIProviderFake {
				if err := CheckEndpoint(p.BaseURL); err != nil {
					return err
				}
			}
		}
		if err := write(ctx, next); err != nil {
			return err
		}
		return recordChange(ctx, stored, next)
	})
	if g := config.GetDynGetter(); g != nil {
		g.InvalidateCache()
	}
	return next, err
}

// setProvider applies a provider's input. A key is never sent to an address the admin didn't give it to: a new type
// or base URL needs the key again, or the key cleared.
func setProvider(p *setting.AIProvider, in ProviderInput) error {
	old := *p
	if in.Type != nil {
		if p.Type = strings.TrimSpace(*in.Type); p.Type == "" {
			*p = setting.AIProvider{}
			return nil
		}
	}
	if in.BaseURL != nil {
		p.BaseURL = strings.TrimSpace(*in.BaseURL)
	}
	if p.BaseURL == "" {
		p.BaseURL = setting.AIDefaultBaseURL(p.Type)
	}
	if in.Model != nil {
		p.Model = strings.TrimSpace(*in.Model)
	}
	switch {
	case in.Key != nil && *in.Key != "":
		if !validKey(*in.Key) {
			return util.NewInvalidArgumentErrorf("the key must be 8 to 1024 characters without control characters")
		}
		enc, err := secret.EncryptSecret(setting.SecretKey, *in.Key)
		if err != nil {
			return err
		}
		log.RegisterSecret(*in.Key)
		p.KeyEnc = enc
	case in.ClearKey:
		p.KeyEnc = ""
	case p.KeyEnc != "" && (p.Type != old.Type || p.BaseURL != old.BaseURL):
		return util.NewInvalidArgumentErrorf("a new provider address needs the key again")
	}
	return nil
}

// lockedState reads the stored settings and locks their row until the transaction ends. A value that can't be read
// counts as no settings, as it does for every reader, so that an admin can save new ones.
func lockedState(ctx context.Context) (state setting.AIState, err error) {
	v, has, err := system_model.GetSettingForUpdate(ctx, setting.Config().AI.DynKey())
	if err != nil || !has || v == "" {
		return state, err
	}
	if err := json.Unmarshal([]byte(v), &state); err != nil {
		log.Error("The stored AI settings can't be read and are replaced: %v", err)
		return setting.AIState{}, nil
	}
	return state, nil
}

func write(ctx context.Context, state setting.AIState) error {
	v, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return system_model.SetSettings(ctx, map[string]string{setting.Config().AI.DynKey(): string(v)})
}

// fields are the audited settings: never a key, and of a base URL no user info, query or fragment.
func fields(s setting.AIState) map[string]any {
	return map[string]any{
		"enabled": s.Enabled, "retention_acknowledged": s.RetentionAcknowledged, "plain_http_hosts": slices.Clone(s.PlainHTTPHosts),
		"chat_type": s.Chat.Type, "chat_base_url": audit_model.URL(s.Chat.BaseURL), "chat_model": s.Chat.Model,
		"embedding_type": s.Embedding.Type, "embedding_base_url": audit_model.URL(s.Embedding.BaseURL), "embedding_model": s.Embedding.Model,
	}
}

// recordChange records admin.ai.settings_changed when anything changed; a new key is recorded only as changed.
func recordChange(ctx context.Context, old, next setting.AIState) error {
	data := audit_model.Changes(fields(old), fields(next))
	for k, changed := range map[string]bool{
		"chat_key_changed":      old.Chat.KeyEnc != next.Chat.KeyEnc,
		"embedding_key_changed": old.Embedding.KeyEnc != next.Embedding.KeyEnc,
	} {
		if changed {
			if data == nil {
				data = map[string]any{}
			}
			data[k] = true
		}
	}
	if data == nil {
		return nil
	}
	return audit_model.Record(ctx, audit_model.Event{
		Action: "admin.ai.settings_changed", Result: audit_model.ResultSuccess, TargetType: "ai", Data: data,
	})
}
