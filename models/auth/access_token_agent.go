// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package auth

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
)

// An agent is a token of an organization or a project that marks an automated agent (#482): its own identity (see
// user_model.NewAccessTokenBot), shown as an agent in the UI, the API and the audit log, with a required expiry of at
// most 365 days. Every token that isn't a personal one can be disabled and enabled again, and limited to client
// addresses (AllowedIPs); for agents that is what one-click disable and the IP allow-list are.

// MaxAllowedIPs caps the entries of a token's IP allow-list.
const MaxAllowedIPs = 64

// MaxEchoedAllowedIP caps, in characters, the refused entry an allow-list error repeats.
const MaxEchoedAllowedIP = 64

// AgentMaxLifetimeDays is the longest an agent token may live, whatever the instance's expiry policy allows.
const AgentMaxLifetimeDays = 365

var (
	// ErrAgentOwner refuses the agent mark on a token other than an organization's or a project's.
	ErrAgentOwner = errors.New("only an organization or project token can be an agent")
	// ErrAllowedIPs refuses an IP allow-list that can't be read or is too long.
	ErrAllowedIPs = errors.New("invalid IP allow-list")
)

// ErrAccessTokenChanged is returned when a token changed after the caller read the row it decided on.
var ErrAccessTokenChanged = errors.New("access token changed meanwhile")

// TokenRef names an access token and the owner, project and repository its audit entries are recorded under.
type TokenRef struct {
	ID                       int64
	Name                     string
	OwnerID, GroupID, RepoID int64
}

// Ref is the token's name and audit scope: its user, its organization (and project), or its repository.
func (t *AccessToken) Ref() TokenRef {
	r := TokenRef{ID: t.ID, Name: t.Name, OwnerID: t.UID}
	switch t.OwnerType {
	case AccessTokenOwnerOrg, AccessTokenOwnerProject:
		r.OwnerID, r.GroupID = t.OwnerID, t.GroupID
	case AccessTokenOwnerRepo:
		r.OwnerID, r.RepoID = 0, t.OwnerID
	}
	return r
}

// ErrAccessTokenDisabled is the refusal of a disabled token.
type ErrAccessTokenDisabled struct {
	TokenRef
}

func (err ErrAccessTokenDisabled) Error() string {
	return fmt.Sprintf("access token %q is disabled", err.Name)
}

func (err ErrAccessTokenDisabled) Unwrap() error {
	return util.ErrPermissionDenied
}

// IsErrAccessTokenDisabled checks if an error is a ErrAccessTokenDisabled.
func IsErrAccessTokenDisabled(err error) bool {
	_, ok := err.(ErrAccessTokenDisabled)
	return ok
}

// IsDisabled reports whether the token was disabled; it grants nothing until it is enabled again.
func (t *AccessToken) IsDisabled() bool {
	return t.DisabledUnix != 0
}

// ParseAllowedIPs returns the stored form of an IP allow-list: each entry an address or a prefix ("10.0.0.0/8",
// "2001:db8::/32"), masked and deduplicated, joined by commas; "" for an empty list (any address). Clients and
// entries are compared as IPv4 when they are IPv4-mapped (::ffff:1.2.3.4 is 1.2.3.4), so an IPv6 entry matches only
// IPv6 clients, and one shorter than /96 that covers the mapped range (::/0) is refused: it could never match the
// IPv4 clients it seems to include.
func ParseAllowedIPs(entries []string) (string, error) {
	echoAllowedIP := func(e string) string { return util.TruncateRunes(util.StripControl(e), MaxEchoedAllowedIP) }
	if len(entries) > MaxAllowedIPs {
		return "", fmt.Errorf("%w: at most %d entries", ErrAllowedIPs, MaxAllowedIPs)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		var p netip.Prefix
		if strings.Contains(e, "/") {
			var err error
			if p, err = netip.ParsePrefix(e); err != nil {
				return "", fmt.Errorf("%w: %q is not an address or a prefix", ErrAllowedIPs, echoAllowedIP(e))
			}
		} else {
			a, err := netip.ParseAddr(e)
			if err != nil || a.Zone() != "" {
				return "", fmt.Errorf("%w: %q is not an address or a prefix", ErrAllowedIPs, echoAllowedIP(e))
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if p.Bits() < 96 && p.Masked().Contains(mappedIPv4) {
			// IPv4 clients are matched as IPv4 (AllowsIP unmaps them), so such an entry would never match them
			return "", fmt.Errorf("%w: %q covers IPv4-mapped addresses, list IPv4 ranges as IPv4", ErrAllowedIPs, echoAllowedIP(e))
		}
		if p.Addr().Is4In6() {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		if s := p.Masked().String(); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return strings.Join(out, ","), nil
}

// mappedIPv4 is the start of the IPv4-mapped range ::ffff:0:0/96.
var mappedIPv4 = netip.AddrFrom16([16]byte{10: 0xff, 11: 0xff})

// AllowedIPList returns the entries of the token's IP allow-list, none when every address is allowed.
func (t *AccessToken) AllowedIPList() []string {
	if t.AllowedIPs == "" {
		return nil
	}
	return strings.Split(t.AllowedIPs, ",")
}

// AllowsIP reports whether the token may be used from the client address: always without an allow-list, never from
// an address that isn't valid (unknown, or ambiguous behind a proxy) or a stored entry that can't be read.
func (t *AccessToken) AllowsIP(addr netip.Addr) bool {
	if t.AllowedIPs == "" {
		return true
	}
	if !addr.IsValid() {
		return false
	}
	addr = addr.Unmap().WithZone("")
	for _, e := range t.AllowedIPList() {
		if p, err := netip.ParsePrefix(e); err == nil && p.Contains(addr) {
			return true
		}
	}
	return false
}

// ValidateAgent refuses the agent mark on a token that is neither an organization's nor a project's.
func ValidateAgent(t *AccessToken) error {
	if t.IsAgent && t.OwnerType != AccessTokenOwnerOrg && t.OwnerType != AccessTokenOwnerProject {
		return ErrAgentOwner
	}
	return nil
}

// SetOwnedAccessTokenDisabled disables (or enables again) the token with the ID of the owner opts names, and records
// it; a token already in that state is left as it is and nothing is recorded. doerID is who did it. With prior (the
// row the caller's checks used) it returns ErrAccessTokenChanged when the token's disabled state differs from it.
func SetOwnedAccessTokenDisabled(ctx context.Context, opts FindOwnedAccessTokensOptions, id int64, disabled bool, doerID int64, prior *AccessToken) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		t := &AccessToken{}
		if has, err := db.GetEngine(ctx).Where(opts.ToConds()).And("id = ?", id).Get(t); err != nil {
			return err
		} else if !has {
			return ErrAccessTokenNotExist{}
		}
		if prior != nil && t.DisabledUnix != prior.DisabledUnix {
			return ErrAccessTokenChanged
		}
		if t.IsDisabled() == disabled {
			return nil
		}
		action, state := "credential.access_token.enabled", &AccessToken{}
		if disabled {
			action, state.DisabledUnix, state.DisabledByID = "credential.access_token.disabled", timeutil.TimeStampNow(), doerID
		}
		cnt, err := db.GetEngine(ctx).Where(opts.ToConds()).And("id = ? AND disabled_unix = ?", id, t.DisabledUnix).
			Cols("disabled_unix", "disabled_by_id").NoAutoTime().Update(state)
		if err != nil {
			return err
		} else if cnt != 1 {
			return ErrAccessTokenNotExist{} // revoked or changed meanwhile
		}
		return recordAccessToken(ctx, strings.TrimPrefix(action, "credential.access_token."), t, map[string]any{"name": t.Name, "agent": t.IsAgent})
	})
}

// SetOwnedAccessTokenAllowedIPs replaces the IP allow-list (stored form, see ParseAllowedIPs) of the token with the ID
// of the owner opts names, and records the change; an unchanged list records nothing. With prior it returns
// ErrAccessTokenChanged when the stored list differs from prior's.
func SetOwnedAccessTokenAllowedIPs(ctx context.Context, opts FindOwnedAccessTokensOptions, id int64, allowedIPs string, prior *AccessToken) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		t := &AccessToken{}
		if has, err := db.GetEngine(ctx).Where(opts.ToConds()).And("id = ?", id).Get(t); err != nil {
			return err
		} else if !has {
			return ErrAccessTokenNotExist{}
		}
		if prior != nil && t.AllowedIPs != prior.AllowedIPs {
			return ErrAccessTokenChanged
		}
		if t.AllowedIPs == allowedIPs {
			return nil
		}
		if cnt, err := db.GetEngine(ctx).Where(opts.ToConds()).And("id = ? AND allowed_ips = ?", id, t.AllowedIPs).
			Cols("allowed_ips").NoAutoTime().Update(&AccessToken{AllowedIPs: allowedIPs}); err != nil {
			return err
		} else if cnt != 1 {
			return ErrAccessTokenChanged
		}
		before := t.AllowedIPList()
		t.AllowedIPs = allowedIPs
		return recordAccessToken(ctx, strings.TrimPrefix("credential.access_token.updated", "credential.access_token."), t, map[string]any{
			"name": t.Name, "agent": t.IsAgent,
			"before": map[string]any{"allowed_ips": before}, "after": map[string]any{"allowed_ips": t.AllowedIPList()},
		})
	})
}
