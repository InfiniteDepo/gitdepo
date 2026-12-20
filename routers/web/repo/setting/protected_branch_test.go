// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"strings"
	"testing"
	"unicode/utf8"

	git_model "forgejo.org/models/git"
	"forgejo.org/modules/json"
	api "forgejo.org/modules/structs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The rows kept for the edit page after a validation error are bounded: at most MaxApprovalRules rows, fields cut to
// what a rule holds, and nothing at all past maxPostedApprovalRulesBytes.
func TestPostedApprovalRulesData(t *testing.T) {
	_, ok := postedApprovalRulesData("/p?r", nil)
	assert.False(t, ok, "no rows")

	var rules []*api.ApprovalRule
	for range git_model.MaxApprovalRules + 5 {
		rules = append(rules, &api.ApprovalRule{
			Name:                strings.Repeat("é", 200), // 400 bytes
			PathPatterns:        strings.Repeat("a", 20_000),
			SourceBranchPattern: strings.Repeat("b", 1000),
		})
	}
	_, ok = postedApprovalRulesData("/p?r", rules)
	assert.False(t, ok, "over 64 KiB once cut: 20 rows of 8 KiB paths")

	for _, r := range rules {
		r.PathPatterns = strings.Repeat("a", 1000)
	}
	data, ok := postedApprovalRulesData("/p?r", rules)
	require.True(t, ok)
	assert.LessOrEqual(t, len(data), maxPostedApprovalRulesBytes)
	var posted postedApprovalRules
	require.NoError(t, json.Unmarshal([]byte(data), &posted))
	assert.Equal(t, "/p?r", posted.Page)
	require.Len(t, posted.Rules, git_model.MaxApprovalRules)
	for _, r := range posted.Rules {
		assert.LessOrEqual(t, len(r.Name), 255)
		assert.True(t, utf8.ValidString(r.Name), "cut at a rune boundary")
		assert.Len(t, r.SourceBranchPattern, 255)
		assert.Len(t, r.PathPatterns, 1000)
	}

	rules = []*api.ApprovalRule{{Name: "a", PathPatterns: strings.Repeat("p", git_model.MaxPathPatternBytes+10)}}
	data, ok = postedApprovalRulesData("/p?r", rules)
	require.True(t, ok)
	require.NoError(t, json.Unmarshal([]byte(data), &posted))
	assert.Len(t, posted.Rules[0].PathPatterns, git_model.MaxPathPatternBytes)

	rules = []*api.ApprovalRule{{Name: "a", Usernames: []string{strings.Repeat("u", 70_000)}}}
	_, ok = postedApprovalRulesData("/p?r", rules)
	assert.False(t, ok, "the size cap also covers fields that aren't cut")
}
