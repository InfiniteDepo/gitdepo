// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBranchRulesOverlap(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"main", "main", true},
		{"main", "Main", true},
		{"main", "dev", false},
		{"rel/*", "rel/1.0", true},
		{"rel/*", "REL/1.0", true},
		{"rel/*", "main", false},
		{"rc{,/**}", "rc/1/2", true},
		{"rc{,/**}", "rc", true},
		{"rel/*", "feature/*", false},
		{"rel/*", "rel/1.*", true},
		{"{,**/}hotfix-*", "rel/*", true},
		{"*-ci", "*-docs", false},
		{`feat\[1\]`, "feat[1]", true},
		{`feat\[1\]`, `feat\[2\]`, false},
		{"r*", "rel/*", true},
		{"[!a-z]*", "x", true}, // branch "X"
		{"[a-z]*", "main", true},
		{`feat\[1\]`, "main", false},
	} {
		assert.Equal(t, c.want, BranchRulesOverlap(c.a, c.b), "%s %s", c.a, c.b)
		assert.Equal(t, c.want, BranchRulesOverlap(c.b, c.a), "%s %s", c.b, c.a)
	}
}
