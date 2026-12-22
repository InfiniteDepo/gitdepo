// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package bitbucket

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRuleMatcher(t *testing.T) {
	for rule, want := range map[string]RefMatcher{
		"main":           {ID: "refs/heads/main", DisplayID: "main", Type: MatcherType{ID: "BRANCH", Name: "Branch"}},
		`feat\[1\]`:      {ID: "refs/heads/feat[1]", DisplayID: "feat[1]", Type: MatcherType{ID: "BRANCH", Name: "Branch"}},
		"release/*":      {ID: "refs/heads/release/*", DisplayID: "refs/heads/release/*", Type: MatcherType{ID: "PATTERN", Name: "Pattern"}},
		"release{,/**}":  {ID: "refs/heads/release/**", DisplayID: "refs/heads/release/**", Type: MatcherType{ID: "PATTERN", Name: "Pattern"}},
		"{,**/}hotfix-*": {ID: "refs/heads/**/hotfix-*", DisplayID: "refs/heads/**/hotfix-*", Type: MatcherType{ID: "PATTERN", Name: "Pattern"}},
		"a/{,**/}b":      {ID: "refs/heads/a/**/b", DisplayID: "refs/heads/a/**/b", Type: MatcherType{ID: "PATTERN", Name: "Pattern"}},
		// a glob gitdepo made itself keeps its syntax
		"{main,dev}": {ID: "refs/heads/{main,dev}", DisplayID: "refs/heads/{main,dev}", Type: MatcherType{ID: "PATTERN", Name: "Pattern"}},
	} {
		assert.Equal(t, want, ruleMatcher(rule), rule)
	}
}

func TestBuildKey(t *testing.T) {
	assert.Equal(t, "ci/build", buildKey("ci/build"))
	assert.Equal(t, "lint*", buildKey(`lint\*`))
	assert.Equal(t, "ci/*", buildKey("ci/*"), "a glob gitdepo made itself shows as it is")
}
