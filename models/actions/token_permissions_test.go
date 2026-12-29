// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"testing"

	"forgejo.org/models/perm"
	"forgejo.org/models/unit"

	"github.com/stretchr/testify/assert"
)

func TestMayReadSecureFiles(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    string
		want bool
	}{
		{name: "legacy", p: "", want: true},
		{name: "secure-files read", p: TokenPermissions{TokenSecureFiles: perm.AccessModeRead}.Encode(), want: true},
		{name: "block without it", p: TokenPermissions{unit.TypeCode: perm.AccessModeWrite}.Encode(), want: false},
		{name: "empty block", p: TokenPermissions{}.Encode(), want: false},
		{name: "invalid", p: "{", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, (&ActionTask{TokenPermissions: tc.p}).MayReadSecureFiles())
		})
	}
}
