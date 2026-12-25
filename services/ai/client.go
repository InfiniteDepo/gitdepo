// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package ai holds the AI settings an admin configures and sends every request to a provider: the outbound policy,
// the concurrency limits and the provider clients are here, and nothing else builds one.
package ai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"sync"
	"time"

	"forgejo.org/modules/globallock"
	"forgejo.org/modules/hostmatcher"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
)

// MaxUserStreams is the most provider requests one user may have open at once, over all instances.
const MaxUserStreams = 2

// ErrBusy is returned when every provider slot of the process, or every slot of the user, is taken.
var ErrBusy = errors.New("AI is busy, try again later")

// errRedirect is returned for a 3xx answer: a redirect is never followed, so a key never goes to another host.
var errRedirect = errors.New("the provider answered with a redirect")

var (
	dialTimeout   = 10 * time.Second
	headerTimeout = 60 * time.Second

	// aiSlots bounds the provider requests that run at once in this process (2×CPU), like the code search slots.
	aiSlots  = make(chan struct{}, 2*runtime.GOMAXPROCS(0))
	slotWait = 5 * time.Second
)

// hostList is the webhook host policy: the same rule decides where the instance may send code to.
func hostList() *hostmatcher.HostMatchList {
	v := setting.Webhook.AllowedHostList
	if v == "" {
		v = hostmatcher.MatchBuiltinExternal
	}
	return hostmatcher.ParseHostMatchList("webhook.ALLOWED_HOST_LIST", v)
}

// shared is the one client of every provider request, built again only when the host policy changes: a client per
// request would leave its idle connections behind.
var shared struct {
	sync.Mutex
	hosts string
	c     *http.Client
}

// client returns the client of every provider request. The dial checks the resolved address against the host
// policy (DNS rebinding is caught at connect time); there is no proxy, since through one the check would only see
// the proxy; redirects are never followed. The dial check has a fixed 30 s timeout, so the shorter one is a deadline.
func client() *http.Client {
	shared.Lock()
	defer shared.Unlock()
	if shared.c != nil && shared.hosts == setting.Webhook.AllowedHostList {
		return shared.c
	}
	if shared.c != nil {
		shared.c.CloseIdleConnections()
	}
	dial := hostmatcher.NewDialContext("ai", hostList(), nil, nil)
	shared.hosts = setting.Webhook.AllowedHostList
	shared.c = &http.Client{
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				ctx, cancel := context.WithTimeout(ctx, dialTimeout)
				defer cancel()
				return dial(ctx, network, addr)
			},
			TLSHandshakeTimeout:    10 * time.Second,
			ResponseHeaderTimeout:  headerTimeout,
			MaxResponseHeaderBytes: 64 << 10,
			IdleConnTimeout:        90 * time.Second,
			ForceAttemptHTTP2:      true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return shared.c
}

// do sends req and refuses a redirect.
func do(req *http.Request) (*http.Response, error) {
	resp, err := client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 == 3 {
		resp.Body.Close()
		return nil, errRedirect
	}
	return resp, nil
}

// readLimited reads at most n bytes of r and fails on more.
func readLimited(r io.Reader, n int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, n+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > n {
		return nil, errors.New("the provider's answer is too long")
	}
	return b, nil
}

// CheckEndpoint refuses a base URL whose address literal the host policy doesn't allow, or that is this instance.
// Names are checked when dialled: that is the real check.
func CheckEndpoint(raw string) error {
	u, err := setting.ParseAIBaseURL(raw)
	if err != nil {
		return util.NewInvalidArgumentErrorf("%v", err)
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && !hostList().MatchIPAddr(ip) {
		return util.NewInvalidArgumentErrorf("the provider address is not allowed (see ALLOWED_HOST_LIST in the [webhook] section)")
	}
	if setting.IsInstanceHost(u.Hostname(), setting.URLPort(u)) {
		return util.NewInvalidArgumentErrorf("the provider address is this instance")
	}
	return nil
}

// joinURL appends path to the base URL.
func joinURL(base, path string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	return u.JoinPath(path).String(), nil
}

// acquire takes one of the user's slots (a global lock, so the cap holds over every instance) and one of the
// process's. The returned context is cancelled when the user's slot is lost; release frees both.
func acquire(ctx context.Context, userID int64) (context.Context, func(), error) {
	var held context.Context
	var releaseUser globallock.ReleaseFunc
	for n := range MaxUserStreams {
		ok, c, rel, err := globallock.TryLock(ctx, fmt.Sprintf("ai_stream_%d_%d", userID, n))
		if err != nil {
			return nil, nil, err
		}
		if ok {
			held, releaseUser = c, rel
			break
		}
	}
	if releaseUser == nil {
		return nil, nil, ErrBusy
	}
	slots := aiSlots // release gives back the slot it took
	t := time.NewTimer(slotWait)
	defer t.Stop()
	select {
	case slots <- struct{}{}:
	case <-t.C:
		releaseUser()
		return nil, nil, ErrBusy
	case <-ctx.Done():
		releaseUser()
		return nil, nil, ctx.Err()
	}
	return held, func() { <-slots; releaseUser() }, nil
}
