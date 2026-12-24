// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package auth

import (
	"testing"

	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
)

func TestIsMCPResource(t *testing.T) {
	for appURL, cases := range map[string]map[string]bool{
		"https://git.example/": {
			"https://git.example/api/mcp":      true,
			"https://GIT.example:443/api/mcp/": true,
			"https://git.example:8443/api/mcp": false,
			"http://git.example/api/mcp":       false,
			"https://git.example/api/mcp?x=1":  false,
			"https://u@git.example/api/mcp":    false,
		},
		"http://git.example:80/sub/": {
			"http://git.example/sub/api/mcp":    true,
			"http://git.example:80/sub/api/mcp": true,
			"http://git.example/api/mcp":        false,
		},
		"https://[::1]/": {
			"https://[::1]:443/api/mcp": true,
			"https://[::1]/api/mcp":     true,
			"https://[::2]/api/mcp":     false,
		},
	} {
		t.Run(appURL, func(t *testing.T) {
			defer test.MockVariableValue(&setting.AppURL, appURL)()
			for resource, want := range cases {
				assert.Equal(t, want, IsMCPResource(resource), resource)
			}
		})
	}
}
