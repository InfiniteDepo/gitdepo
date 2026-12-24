// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package gitpod

import (
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"
)

// RelayPrefix is where the main instances take the internal API calls of the Git pods' hooks.
const RelayPrefix = "/api/git-pod/internal"

// HookRelay serves the internal API on a Git pod's own socket ([server] INTERNAL_LISTENER_PATH, where the hooks git
// runs call it) by forwarding each call to the main instances at [git_pods] MAIN_URL with a relay token for share.
// The main instances take only the hook calls of repositories on that share.
func HookRelay(share string) (http.Handler, error) {
	target, err := url.Parse(setting.GitPods.MainURL)
	if err != nil {
		return nil, err
	}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = target.Scheme, target.Host, target.Host
			// from the escaped path, so an escaped "/" (in a branch name) stays escaped
			escaped := strings.TrimSuffix(target.EscapedPath(), "/") + RelayPrefix + strings.TrimPrefix(pr.In.URL.EscapedPath(), "/api/internal")
			path, err := url.PathUnescape(escaped)
			if err != nil {
				path, escaped = "/", "/"
			}
			pr.Out.URL.Path, pr.Out.URL.RawPath = path, escaped
			token, err := NewRelayToken(share, time.Now())
			if err != nil {
				log.Error("Git pod %s: relay token: %v", share, err)
			}
			pr.Out.Header.Set("Authorization", "Bearer "+token)
		},
		Transport: transport,
	}, nil
}
