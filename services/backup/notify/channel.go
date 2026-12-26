// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"mime"
	"net"
	"net/textproto"
	"net/url"
	"regexp"
	"slices"
	"strings"

	audit_model "forgejo.org/models/audit"
	backup_model "forgejo.org/models/backup"
	"forgejo.org/models/db"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/hostmatcher"
	"forgejo.org/modules/secret"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	"forgejo.org/modules/validation"

	"golang.org/x/net/http/httpguts"
)

// Limits of a channel's configuration.
const (
	MaxAddresses   = 50
	MaxHeaders     = 20
	MaxSecrets     = 20
	MaxValueLength = 4096
)

var (
	channelNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	secretNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
)

// reservedHeaders are set by the sender itself.
var reservedHeaders = []string{
	"Content-Type", "Content-Length", "Host", "X-Hub-Signature-256", "X-Backup-Event", "X-Backup-Delivery",
	"X-Backup-Timestamp", "X-Backup-Signature-256",
}

// NameValue is a header or named secret as entered. An empty value keeps the stored value of that name.
type NameValue struct{ Name, Value string }

// Input is a change of a channel; a nil field stays as it is. Type and OwnerID are read only when creating.
type Input struct {
	OwnerID    int64
	Type       string
	Name       *string
	IsActive   *bool
	Addresses  *[]string
	SiteAdmins *bool
	OrgOwners  *bool
	URL        *string
	// ContentType is application/json when empty
	ContentType *string
	// Headers and Secrets are the complete lists: a name left out is removed
	Headers *[]NameValue
	Secrets *[]NameValue
	// SigningSecret "" removes the signing secret
	SigningSecret *string
	Template      *string
}

// View is a channel as shown: never a header value or secret, only their names, and of the URL only scheme and
// host (its path or query can hold a token).
type View struct {
	*backup_model.Channel
	Config      *backup_model.ChannelConfig
	URL         string
	HeaderNames []string
	SecretNames []string
	Signed      bool
}

// GetView reads a channel for display.
func GetView(ctx context.Context, id int64) (*View, error) {
	c, err := backup_model.GetChannel(ctx, id)
	if err != nil {
		return nil, err
	}
	return toView(c)
}

func toView(c *backup_model.Channel) (*View, error) {
	cfg, err := c.ParseConfig()
	if err != nil {
		return nil, err
	}
	v := &View{Channel: c, Config: cfg, Signed: cfg.SigningSecretEnc != "", HeaderNames: []string{}, SecretNames: []string{}}
	if origin := channelOrigin(cfg); origin != "" {
		v.URL = origin + "/…"
	}
	for _, h := range cfg.Headers {
		v.HeaderNames = append(v.HeaderNames, h.Name)
	}
	for _, s := range cfg.Secrets {
		v.SecretNames = append(v.SecretNames, s.Name)
	}
	return v, nil
}

// ListViews lists every channel for display.
func ListViews(ctx context.Context) ([]*View, error) {
	list, err := backup_model.FindChannels(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*View, 0, len(list))
	for _, c := range list {
		v, err := toView(c)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func encrypt(v string) (string, error) { return secret.EncryptSecret(setting.SecretKey, v) }
func decrypt(v string) (string, error) { return secret.DecryptSecret(setting.SecretKey, v) }

// channelOrigin is the scheme and host of the channel's URL, "" for none.
func channelOrigin(cfg *backup_model.ChannelConfig) string {
	if cfg.URLEnc == "" {
		return ""
	}
	u, err := decrypt(cfg.URLEnc)
	if err != nil {
		return ""
	}
	return audit_model.Origin(u)
}

// errRender asks Save to render the sample payload of the configuration it was about to store.
var errRender = errors.New("render the sample")

// renderSample checks the payload template of a configuration against a sample event; mockable.
var renderSample = validateConfig

func validateConfig(_ context.Context, cfg *backup_model.ChannelConfig) error {
	names := make([]string, 0, len(cfg.Secrets))
	for _, s := range cfg.Secrets {
		names = append(names, s.Name)
	}
	return ValidateTemplate(cfg.Template, cfg.ContentType, names)
}

// renderKey names what the sample payload depends on: the template, the content type and the secret names.
func renderKey(cfg *backup_model.ChannelConfig) string {
	if cfg.Template == "" {
		return ""
	}
	names := make([]string, 0, len(cfg.Secrets))
	for _, s := range cfg.Secrets {
		names = append(names, s.Name)
	}
	return fmt.Sprintf("%q %q %q", cfg.Template, cfg.ContentType, names)
}

// Save creates (id 0) or changes a channel, and records it in the audit log. The sample payload is rendered outside
// the transaction: the transaction stops at a configuration not rendered yet, and runs again once it was.
func Save(ctx context.Context, id int64, in Input) (*backup_model.Channel, error) {
	if in.Template != nil {
		if err := CheckTemplate(*in.Template); err != nil {
			return nil, err
		}
	}
	rendered := ""
	for range 3 {
		var pending backup_model.ChannelConfig
		saved, err := save(ctx, id, in, rendered, &pending)
		if !errors.Is(err, errRender) {
			return saved, err
		}
		if err := renderSample(ctx, &pending); err != nil {
			return nil, err
		}
		rendered = renderKey(&pending)
	}
	return nil, util.NewAlreadyExistErrorf("the channel was changed meanwhile, try again")
}

// save is the transaction of Save; it returns errRender, with the configuration in pending, unless that
// configuration's sample was rendered.
func save(ctx context.Context, id int64, in Input, rendered string, pending *backup_model.ChannelConfig) (*backup_model.Channel, error) {
	var saved *backup_model.Channel
	err := db.WithTx(ctx, func(ctx context.Context) error {
		c := &backup_model.Channel{OwnerID: in.OwnerID, Type: in.Type, IsActive: true}
		old := &backup_model.ChannelConfig{}
		if id != 0 {
			var err error
			if c, err = backup_model.GetChannel(ctx, id); err != nil {
				return err
			}
			if old, err = c.ParseConfig(); err != nil {
				return err
			}
		}
		before := *c
		cfg := *old
		if err := apply(ctx, c, &cfg, old, in); err != nil {
			return err
		}
		if renderKey(&cfg) != rendered {
			*pending = cfg
			return errRender
		}
		if used, err := backup_model.IsChannelNameUsed(ctx, c.OwnerID, c.Name, c.ID); err != nil {
			return err
		} else if used {
			return util.NewAlreadyExistErrorf("a channel named %q exists", c.Name)
		}
		if err := c.SetConfig(&cfg); err != nil {
			return err
		}
		if id == 0 {
			if err := backup_model.InsertChannel(ctx, c); err != nil {
				return err
			}
			saved = c
			return recordChannel(ctx, "admin.backup_channel.created", c, &cfg, nil)
		}
		if err := backup_model.UpdateChannel(ctx, c); err != nil {
			return err
		}
		saved = c
		if data := channelChanges(&before, old, c, &cfg); data != nil {
			return recordChannel(ctx, "admin.backup_channel.updated", c, &cfg, data)
		}
		return nil
	})
	return saved, err
}

// Delete removes a channel and its delivery history.
func Delete(ctx context.Context, id int64) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		c, err := backup_model.GetChannel(ctx, id)
		if err != nil {
			return err
		}
		cfg, err := c.ParseConfig()
		if err != nil {
			return err
		}
		if err := backup_model.DeleteChannel(ctx, id); err != nil {
			return err
		}
		return recordChannel(ctx, "admin.backup_channel.deleted", c, cfg, nil)
	})
}

func apply(ctx context.Context, c *backup_model.Channel, cfg, old *backup_model.ChannelConfig, in Input) error {
	if c.ID == 0 {
		if c.Type != backup_model.ChannelEmail && c.Type != backup_model.ChannelHTTP {
			return util.NewInvalidArgumentErrorf("type must be email or http")
		}
		if c.OwnerID != 0 {
			owner, err := user_model.GetUserByID(ctx, c.OwnerID)
			if err != nil {
				return err
			}
			if !owner.IsOrganization() {
				return util.NewInvalidArgumentErrorf("the owner of a channel must be an organization")
			}
		}
	}
	if in.Name != nil {
		c.Name = *in.Name
	}
	if !channelNameRe.MatchString(c.Name) {
		return util.NewInvalidArgumentErrorf("name: lower-case letters, digits and dashes, at most 64")
	}
	if in.IsActive != nil {
		c.IsActive = *in.IsActive
	}
	if c.Type == backup_model.ChannelEmail {
		return applyEmail(c, cfg, in)
	}
	return applyHTTP(cfg, old, in)
}

func applyEmail(c *backup_model.Channel, cfg *backup_model.ChannelConfig, in Input) error {
	if in.URL != nil || in.ContentType != nil || in.Headers != nil || in.Secrets != nil || in.SigningSecret != nil || in.Template != nil {
		return util.NewInvalidArgumentErrorf("an email channel has no URL, content type, headers, secrets or template")
	}
	if in.Addresses != nil {
		cfg.Addresses = nil
		for _, a := range *in.Addresses {
			a = strings.TrimSpace(a)
			if a == "" || slices.Contains(cfg.Addresses, a) {
				continue
			}
			if err := validation.ValidateEmailForAdmin(a); err != nil {
				return util.NewInvalidArgumentErrorf("invalid address %q", a)
			}
			cfg.Addresses = append(cfg.Addresses, a)
		}
	}
	if len(cfg.Addresses) > MaxAddresses {
		return util.NewInvalidArgumentErrorf("at most %d addresses", MaxAddresses)
	}
	if in.SiteAdmins != nil {
		cfg.SiteAdmins = *in.SiteAdmins
	}
	if in.OrgOwners != nil {
		cfg.OrgOwners = *in.OrgOwners
	}
	if cfg.OrgOwners && c.OwnerID == 0 {
		return util.NewInvalidArgumentErrorf("org_owners needs a channel of an organization")
	}
	if len(cfg.Addresses) == 0 && !cfg.SiteAdmins && !cfg.OrgOwners {
		return util.NewInvalidArgumentErrorf("an email channel needs addresses, site_admins or org_owners")
	}
	return nil
}

func applyHTTP(cfg, old *backup_model.ChannelConfig, in Input) error {
	if in.Addresses != nil || in.SiteAdmins != nil || in.OrgOwners != nil {
		return util.NewInvalidArgumentErrorf("an http channel has no addresses, site_admins or org_owners")
	}
	oldURL := ""
	if old.URLEnc != "" {
		var err error
		if oldURL, err = decrypt(old.URLEnc); err != nil {
			return err
		}
	}
	target := oldURL
	if in.URL != nil {
		target = strings.TrimSpace(*in.URL)
	}
	if err := checkURL(target); err != nil {
		return err
	}
	if target != oldURL {
		var err error
		if cfg.URLEnc, err = encrypt(target); err != nil {
			return err
		}
	}
	// a new URL needs every stored value again, so that nobody can send the stored values to a place of their choice
	newURL := oldURL != "" && target != oldURL
	keep := !newURL
	if in.ContentType != nil {
		cfg.ContentType = strings.TrimSpace(*in.ContentType)
	}
	if cfg.ContentType == "" {
		cfg.ContentType = "application/json"
	}
	if _, _, err := mime.ParseMediaType(cfg.ContentType); err != nil || strings.ContainsAny(cfg.ContentType, "\r\n") {
		return util.NewInvalidArgumentErrorf("invalid content type")
	}
	var err error
	if in.Headers != nil {
		if cfg.Headers, err = namedValues(*in.Headers, old.Headers, keep, MaxHeaders, checkHeaderName, "header"); err != nil {
			return err
		}
	} else if newURL && len(cfg.Headers) > 0 {
		return util.NewInvalidArgumentErrorf("a new URL needs the header values again")
	}
	if in.Secrets != nil {
		if cfg.Secrets, err = namedValues(*in.Secrets, old.Secrets, keep, MaxSecrets, checkSecretName, "secret"); err != nil {
			return err
		}
	} else if newURL && len(cfg.Secrets) > 0 {
		return util.NewInvalidArgumentErrorf("a new URL needs the secret values again")
	}
	if in.SigningSecret != nil {
		cfg.SigningSecretEnc = ""
		if *in.SigningSecret != "" {
			if len(*in.SigningSecret) > MaxValueLength {
				return util.NewInvalidArgumentErrorf("the signing secret is too long")
			}
			if cfg.SigningSecretEnc, err = encrypt(*in.SigningSecret); err != nil {
				return err
			}
		}
	} else if newURL && cfg.SigningSecretEnc != "" {
		return util.NewInvalidArgumentErrorf("a new URL needs the signing secret again")
	}
	if in.Template != nil {
		cfg.Template = *in.Template
	}
	return nil // Save renders the template's sample, outside its transaction
}

// checkURL takes an http(s) URL without user info. An address literal the host policy refuses is refused here, a
// name when it's dialled.
func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Fragment != "" {
		return util.NewInvalidArgumentErrorf("url: an http(s) URL without user info")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && !hostList().MatchIPAddr(ip) {
		return util.NewInvalidArgumentErrorf("the URL's address is not allowed (see ALLOWED_HOST_LIST in the [webhook] section)")
	}
	return nil
}

// hostList is the webhook host policy.
func hostList() *hostmatcher.HostMatchList {
	v := setting.Webhook.AllowedHostList
	if v == "" {
		v = hostmatcher.MatchBuiltinExternal
	}
	return hostmatcher.ParseHostMatchList("webhook.ALLOWED_HOST_LIST", v)
}

func checkHeaderName(n string) (string, error) {
	if !httpguts.ValidHeaderFieldName(n) {
		return "", util.NewInvalidArgumentErrorf("invalid header name %q", n)
	}
	for _, r := range reservedHeaders {
		if strings.EqualFold(r, n) {
			return "", util.NewInvalidArgumentErrorf("the header %s is set by the sender", r)
		}
	}
	return textproto.CanonicalMIMEHeaderKey(n), nil
}

func checkSecretName(n string) (string, error) {
	if !secretNameRe.MatchString(n) {
		return "", util.NewInvalidArgumentErrorf("secret names: letters, digits and underscores, not starting with a digit")
	}
	return n, nil
}

// namedValues encrypts the entered values; an empty value keeps the stored one of the same name when keep is set.
func namedValues(in []NameValue, stored []backup_model.NamedValue, keep bool, limit int, check func(string) (string, error), what string) ([]backup_model.NamedValue, error) {
	if len(in) > limit {
		return nil, util.NewInvalidArgumentErrorf("at most %d %ss", limit, what)
	}
	out := make([]backup_model.NamedValue, 0, len(in))
	for _, nv := range in {
		name, err := check(strings.TrimSpace(nv.Name))
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(out, func(o backup_model.NamedValue) bool { return o.Name == name }) {
			return nil, util.NewInvalidArgumentErrorf("the %s %s is given twice", what, name)
		}
		if nv.Value == "" {
			i := slices.IndexFunc(stored, func(s backup_model.NamedValue) bool { return s.Name == name })
			if !keep || i < 0 {
				return nil, util.NewInvalidArgumentErrorf("the %s %s needs a value", what, name)
			}
			out = append(out, stored[i])
			continue
		}
		if len(nv.Value) > MaxValueLength || strings.ContainsAny(nv.Value, "\r\n\x00") ||
			(what == "header" && !httpguts.ValidHeaderFieldValue(nv.Value)) {
			return nil, util.NewInvalidArgumentErrorf("invalid value of the %s %s", what, name)
		}
		enc, err := encrypt(nv.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, backup_model.NamedValue{Name: name, ValueEnc: enc})
	}
	return out, nil
}

// channelFields are the audited fields of a channel: never a value, and of the URL only scheme and host (a path can hold a token).
func channelFields(c *backup_model.Channel, cfg *backup_model.ChannelConfig) map[string]any {
	f := map[string]any{"id": c.ID, "owner_id": c.OwnerID, "name": c.Name, "type": c.Type, "is_active": c.IsActive}
	if c.Type == backup_model.ChannelEmail {
		f["addresses"], f["site_admins"], f["org_owners"] = slices.Clone(cfg.Addresses), cfg.SiteAdmins, cfg.OrgOwners
		return f
	}
	headers, secrets := []string{}, []string{}
	for _, h := range cfg.Headers {
		headers = append(headers, h.Name)
	}
	for _, s := range cfg.Secrets {
		secrets = append(secrets, s.Name)
	}
	f["endpoint"], f["content_type"], f["header_names"], f["secret_names"] = channelOrigin(cfg), cfg.ContentType, headers, secrets
	f["signed"], f["templated"] = cfg.SigningSecretEnc != "", cfg.Template != ""
	return f
}

// channelChanges is the data of an edit, nil when nothing changed. A new value is recorded only as changed.
func channelChanges(before *backup_model.Channel, old *backup_model.ChannelConfig, c *backup_model.Channel, cfg *backup_model.ChannelConfig) map[string]any {
	data := audit_model.Changes(channelFields(before, old), channelFields(c, cfg))
	flags := map[string]bool{
		"headers_changed":  !slices.Equal(old.Headers, cfg.Headers),
		"secrets_changed":  !slices.Equal(old.Secrets, cfg.Secrets),
		"signing_changed":  old.SigningSecretEnc != cfg.SigningSecretEnc,
		"template_changed": old.Template != cfg.Template, // its text isn't recorded
		"url_changed":      old.URLEnc != cfg.URLEnc,     // only its origin is
	}
	for k, v := range flags {
		if v {
			if data == nil {
				data = map[string]any{}
			}
			data[k] = true
		}
	}
	return data
}

func recordChannel(ctx context.Context, action string, c *backup_model.Channel, cfg *backup_model.ChannelConfig, data map[string]any) error {
	fields := channelFields(c, cfg)
	maps.Copy(fields, data)
	return audit_model.Record(ctx, audit_model.Event{
		Action: action, Result: audit_model.ResultSuccess, OwnerID: c.OwnerID, TargetType: "backup_channel",
		TargetID: c.ID, TargetName: c.Name, Data: fields,
	})
}
