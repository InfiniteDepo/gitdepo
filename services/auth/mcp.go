// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package auth

import (
	"context"
	"net/url"
	"strings"

	"forgejo.org/modules/setting"
)

// MCPDefaultScopes are the scopes of an MCP authorization that names none: reading repositories, issues and
// organizations, the scopes the MCP endpoint's protected resource metadata lists.
var MCPDefaultScopes = []string{"read:repository", "read:issue", "read:organization"}

// MCPResource is the resource indicator (RFC 8707) of the MCP endpoint, the audience of the OAuth2 tokens issued
// for it.
func MCPResource() string {
	return setting.AppURL + "api/mcp"
}

// IsMCPResource reports whether resource names the MCP endpoint: scheme and host compare case-insensitively, a
// trailing slash is ignored, a query or fragment never matches.
func IsMCPResource(resource string) bool {
	u, err := url.Parse(resource)
	if err != nil || u.RawQuery != "" || u.Fragment != "" || u.User != nil || u.Opaque != "" {
		return false
	}
	m, err := url.Parse(MCPResource())
	if err != nil {
		return false
	}
	return strings.EqualFold(u.Scheme, m.Scheme) && strings.EqualFold(origin(u), origin(m)) &&
		strings.TrimSuffix(u.EscapedPath(), "/") == m.EscapedPath()
}

// origin is the host of u without its scheme's default port.
func origin(u *url.URL) string {
	switch port := u.Port(); {
	case port == "443" && strings.EqualFold(u.Scheme, "https"), port == "80" && strings.EqualFold(u.Scheme, "http"):
		return strings.TrimSuffix(u.Host, ":"+port)
	}
	return u.Host
}

type mcpRequestKey struct{}

// WithMCPRequest marks ctx as serving an MCP request: the MCP endpoint itself and the API requests its tools send.
// There an OAuth2 token authenticates only when it was issued for the MCP resource, and such a token authenticates
// nowhere else.
func WithMCPRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, mcpRequestKey{}, true)
}

// IsMCPRequest reports whether ctx was marked by WithMCPRequest.
func IsMCPRequest(ctx context.Context) bool {
	v, _ := ctx.Value(mcpRequestKey{}).(bool)
	return v
}
