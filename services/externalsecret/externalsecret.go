// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package externalsecret resolves Actions secrets that refer to a secret in an external store, through a provider per
// kind of store. Values live only in the Session of one task and are never stored or logged.
package externalsecret

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	secret_model "forgejo.org/models/secret"
	"forgejo.org/modules/hostmatcher"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
)

// Reason codes of a failed resolution. Their text is all a job or a page shows: never the store's error text.
const (
	ReasonNoGrant    = "no_grant"
	ReasonConnection = "connection"
	ReasonSignIn     = "sign_in"
	ReasonNotFound   = "not_found"
	ReasonForbidden  = "forbidden"
	ReasonTimeout    = "timeout"
	ReasonBlocked    = "blocked_host"
	ReasonTooLarge   = "too_large"
	ReasonBusy       = "busy"
	ReasonCancelled  = "cancelled"
	ReasonValue      = "invalid_value"
	ReasonError      = "error"
)

var reasonText = map[string]string{
	ReasonNoGrant:    "no grant allows this reference here (it may have been revoked)",
	ReasonConnection: "its connection is gone or no longer lists the vault",
	ReasonSignIn:     "the connection could not sign in",
	ReasonNotFound:   "the secret or version does not exist in the vault",
	ReasonForbidden:  "the connection may not read the secret",
	ReasonTimeout:    "the store did not answer in time",
	ReasonBlocked:    "the outbound host policy refuses the address",
	ReasonTooLarge:   "the value is larger than 64 KiB",
	ReasonBusy:       "too many secrets of this owner were being read for too long; run the job again",
	ReasonCancelled:  "the request ended before the secret was read; run the job again",
	ReasonValue:      `its value is not a JSON object with "username" and "password"`,
	ReasonError:      "the store could not be read",
}

// Error is a failed resolution; its text is a fixed sentence for its Reason.
type Error struct {
	Reason   string
	notAsked bool // it failed before the store was asked
}

func (e *Error) Error() string { return reasonText[e.Reason] }

func fail(reason string) error { return &Error{Reason: reason} }

// Reason returns the reason code of err, ReasonError for an error that isn't an *Error.
func Reason(err error) string {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Reason
	}
	return ReasonError
}

// IsError tells if err is a failed resolution, whose text is safe to show.
func IsError(err error) bool { _, ok := errors.AsType[*Error](err); return ok }

// Retryable tells if the same resolution can succeed when it is tried again later, with nothing changed.
func Retryable(err error) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && (e.Reason == ReasonBusy || e.Reason == ReasonTimeout || e.Reason == ReasonCancelled)
}

// NotAsked tells if the resolution failed before its store was asked: while it waited for its turn.
func NotAsked(err error) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && e.notAsked
}

// MaxConcurrentPerOwner is how many references of one owner (organization or user) are read from a store at a time,
// over all tasks: a slow vault of one owner never holds up the jobs of another. One more waits for a slot.
var MaxConcurrentPerOwner = 4

type ownerSlot struct {
	slots   chan struct{}
	waiting int // the resolutions that hold or wait for a slot
}

var (
	ownerSlotsMu sync.Mutex
	ownerSlots   = map[int64]*ownerSlot{}
)

// acquireOwner takes one of the owner's slots, waiting for one until ctx is done (then ok is false); release gives it
// back.
func acquireOwner(ctx context.Context, ownerID int64) (release func(), ok bool) {
	ownerSlotsMu.Lock()
	o := ownerSlots[ownerID]
	if o == nil {
		o = &ownerSlot{slots: make(chan struct{}, MaxConcurrentPerOwner)}
		ownerSlots[ownerID] = o
	}
	o.waiting++
	ownerSlotsMu.Unlock()
	leave := func() {
		ownerSlotsMu.Lock()
		defer ownerSlotsMu.Unlock()
		if o.waiting--; o.waiting == 0 {
			delete(ownerSlots, ownerID)
		}
	}
	select {
	case o.slots <- struct{}{}:
		return func() { <-o.slots; leave() }, true
	case <-ctx.Done():
		leave()
		return nil, false
	}
}

// Resolved is the value of a reference and the version it was read at.
type Resolved struct{ Value, Version string }

// Provider reads the secrets of one kind of store.
type Provider interface {
	Resolve(ctx context.Context, s *Session, ref *secret_model.Reference) (Resolved, error)
}

var providers = map[string]Provider{secret_model.ProviderAzureKeyVault: azureKeyVault{}}

// Session resolves the references of one task: each reference and each sign-in is done once, and nothing outlives it.
// Past Deadline (if set) every store request fails as a timeout, so the references of a task take at most that long.
type Session struct {
	Deadline time.Time

	tokens map[int64]string
	values map[secret_model.Reference]Resolved
}

// NewSession returns an empty session.
func NewSession() *Session {
	return &Session{tokens: map[int64]string{}, values: map[secret_model.Reference]Resolved{}}
}

// Resolve returns the value of the secret's reference. The grant is checked again first, at the secret's scope as it
// is now, since it may have been revoked or the repository moved.
func (s *Session) Resolve(ctx context.Context, sec *secret_model.Secret) (Resolved, error) {
	ref := sec.Reference
	if ref == nil {
		return Resolved{}, fail(ReasonError)
	}
	scope, err := secret_model.ScopeOf(ctx, sec)
	if err != nil {
		log.Error("scope of secret %d: %v", sec.ID, err)
		return Resolved{}, fail(ReasonError)
	}
	if err := secret_model.CheckGrant(ctx, scope, ref); err != nil {
		if !errors.Is(err, secret_model.ErrNoGrant) {
			log.Error("grant of secret %d: %v", sec.ID, err)
			return Resolved{}, fail(ReasonError)
		}
		return Resolved{}, fail(ReasonNoGrant)
	}
	if r, ok := s.values[*ref]; ok {
		return r, nil
	}
	p := providers[ref.Provider]
	if p == nil {
		return Resolved{}, fail(ReasonConnection)
	}
	// the wait for a slot of the owner and the request share the time that is left: the session's, else one request's
	deadline := time.Now().Add(RequestTimeout)
	if !s.Deadline.IsZero() {
		if !s.Deadline.After(time.Now()) {
			return Resolved{}, &Error{ReasonTimeout, true}
		}
		deadline = s.Deadline
	}
	wait, cancelWait := context.WithDeadline(ctx, deadline)
	release, ok := acquireOwner(wait, scope.OwnerID)
	cancelWait()
	switch {
	case ok:
	case ctx.Err() == nil: // only the wait's own deadline: the owner's slots stayed taken
		return Resolved{}, &Error{ReasonBusy, true}
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return Resolved{}, &Error{ReasonTimeout, true}
	default: // the request or the job ended
		return Resolved{}, &Error{ReasonCancelled, true}
	}
	defer release()
	if d := time.Now().Add(RequestTimeout); d.Before(deadline) {
		deadline = d
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	r, err := p.Resolve(ctx, s, ref)
	if err != nil {
		return Resolved{}, err
	}
	if ref.Type == secret_model.TypeUsernamePassword {
		if _, _, err := secret_model.SplitUsernamePassword(r.Value); err != nil {
			return Resolved{}, fail(ReasonValue)
		}
	}
	if len(r.Value) > secret_model.MaxValueSize {
		return Resolved{}, fail(ReasonTooLarge)
	}
	s.values[*ref] = r
	return r, nil
}

// RequestTimeout bounds the resolution of one reference, sign-in included.
var RequestTimeout = 10 * time.Second

// maxResponse bounds every response body read from a store.
const maxResponse = 256 << 10

// Transport replaces the transport of the outbound client (tests: a fake store).
var Transport http.RoundTripper

var (
	transportMu   sync.Mutex
	transportList string
	transport     http.RoundTripper
)

// defaultTransport is the transport for [actions] SECRET_STORE_ALLOWED_HOST_LIST as it is now, made again when the
// setting changes.
func defaultTransport() http.RoundTripper {
	list := setting.Actions.SecretStoreAllowedHostList
	if list == "" {
		list = hostmatcher.MatchBuiltinExternal
	}
	transportMu.Lock()
	defer transportMu.Unlock()
	if transport == nil || transportList != list {
		transportList = list
		transport = &http.Transport{
			// no proxy: it would hide the target address from the host check
			DialContext:           hostmatcher.NewDialContext("external_secret", hostmatcher.ParseHostMatchList("actions.SECRET_STORE_ALLOWED_HOST_LIST", list), nil, nil),
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout:   RequestTimeout,
			ResponseHeaderTimeout: RequestTimeout,
			DisableCompression:    true,
			IdleConnTimeout:       30 * time.Second,
		}
	}
	return transport
}

// do sends req with the outbound rules of the stores: the instance's host policy ([actions] SECRET_STORE_ALLOWED_HOST_LIST) on the
// resolved address of every connection, no redirects (every request carries a credential), and at most maxResponse
// bytes read. It returns the status and the body; a transport failure is an *Error.
func do(req *http.Request) (int, []byte, error) {
	t := Transport
	if t == nil {
		t = defaultTransport()
	}
	c := &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		// the error's URL holds the secret's name: log only the host and the reason
		reason := classify(req.Context(), err)
		log.Warn("external secret request to %s failed: %s", req.URL.Host, reason)
		return 0, nil, fail(reason)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return 0, nil, fail(classify(req.Context(), err))
	}
	if len(body) > maxResponse {
		return 0, nil, fail(ReasonTooLarge)
	}
	return resp.StatusCode, body, nil
}

func classify(ctx context.Context, err error) string {
	var ne net.Error
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return ReasonTimeout
	case strings.Contains(err.Error(), "external_secret can only call"), strings.Contains(err.Error(), "external_secret can not call"):
		return ReasonBlocked
	}
	return ReasonError
}
