// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"forgejo.org/modules/json"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

const rulesFileExample = `version: 1
groups:
  docs: ["@alice", "@org/docs"]
branches:
  - match: main
    checks:
      minApprovals: 2
      codeOwnerApprovals: 1
      requireHumanApproval: true
      buildsGreen: {required: ["ci/build", "ci/test"]}
      noNeedsWork: true
      tasksResolved: true
      conversationsResolved: true
      upToDate: true
      resetApprovals: diff
  - match: "release/*"
    checks: {minApprovals: 1, buildsGreen: true}
  - match: "regex:hotfix-[0-9]+"
    checks: {resetApprovals: always}
defaultReviewers:
  - target: main
    source: "feature/**"
    paths: ["docs/**"]
    reviewers: ["@@docs"]
    pick: {random: 1}
  - target: "*"
    reviewers: ["@bob"]
`

func rulesSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(RulesFileSchema))
	require.NoError(t, err)
	c := jsonschema.NewCompiler()
	require.NoError(t, c.AddResource("rules.json", doc))
	s, err := c.Compile("rules.json")
	require.NoError(t, err)
	return s
}

// schemaAccepts validates a YAML rules file against the JSON Schema.
func schemaAccepts(t *testing.T, s *jsonschema.Schema, content string) bool {
	t.Helper()
	var v any
	require.NoError(t, yaml.Unmarshal([]byte(content), &v))
	j, err := json.Marshal(v)
	require.NoError(t, err)
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(j))
	require.NoError(t, err)
	return s.Validate(inst) == nil
}

func TestParseRulesFile(t *testing.T) {
	f, problems := ParseRulesFile([]byte(rulesFileExample))
	require.Empty(t, problems)
	assert.Equal(t, int64(2), f.Branches[0].Checks.MinApprovals)
	assert.Equal(t, []string{"ci/build", "ci/test"}, f.Branches[0].Checks.BuildsGreen.Required)
	assert.True(t, f.Branches[1].Checks.BuildsGreen.Enabled)
	assert.Empty(t, f.Branches[1].Checks.BuildsGreen.Required)
	assert.Equal(t, 1, f.DefaultReviewers[0].Pick.Random)
	assert.True(t, schemaAccepts(t, rulesSchema(t), rulesFileExample))

	for name, tc := range map[string]struct {
		content string
		problem string
		schema  bool // the JSON Schema accepts it too (a check only the server can make)
	}{
		"empty":          {"", "the file is empty", false},
		"version":        {"version: 2", "version: must be 1", false},
		"unknown key":    {"version: 1\nbranch: []", "line 2: field branch not found", false},
		"unknown check":  {"version: 1\nbranches: [{match: main, checks: {minApproval: 1}}]", "field minApproval not found", false},
		"unknown builds": {"version: 1\nbranches: [{match: main, checks: {buildsGreen: {require: [x]}}}]", "field require not found in buildsGreen", false},
		"not yaml":       {"version: [", "did not find expected node content", false},
		"two documents":  {"version: 1\n---\nversion: 1", "one YAML document", false},
		"negative":       {"version: 1\nbranches: [{match: main, checks: {minApprovals: -1}}]", "branches[0].checks.minApprovals: must be 0 to 100", false},
		"too many":       {"version: 1\nbranches: [{match: main, checks: {codeOwnerApprovals: 101}}]", "codeOwnerApprovals: must be 0 to 100", false},
		"reset mode":     {"version: 1\nbranches: [{match: main, checks: {resetApprovals: never}}]", "resetApprovals: must be diff, always or codeOwners", false},
		"no match":       {"version: 1\nbranches: [{checks: {minApprovals: 1}}]", "branches[0].match", false},
		"bad regex":      {"version: 1\nbranches: [{match: 'regex:(', checks: {}}]", "branches[0].match", true},
		"bad glob":       {"version: 1\nbranches: [{match: 'a[', checks: {}}]", "branches[0].match", true},
		"unknown group":  {"version: 1\ndefaultReviewers: [{target: main, reviewers: ['@@nobody']}]", `the group "nobody" is not in groups`, true},
		"bad reviewer":   {"version: 1\ndefaultReviewers: [{target: main, reviewers: ['alice']}]", `"alice" is no`, false},
		"no reviewer":    {"version: 1\ndefaultReviewers: [{target: main, reviewers: []}]", "1 to 100 reviewers", false},
		"pick":           {"version: 1\ndefaultReviewers: [{target: main, reviewers: ['@a'], pick: {random: 0}}]", "pick.random", false},
		"path":           {"version: 1\ndefaultReviewers: [{target: main, reviewers: ['@a'], paths: ['a;b']}]", "must not be empty or hold ';'", false},
		"group member":   {"version: 1\ngroups: {g: ['@@h']}", `"@@h" is no`, false},
		"large":          {"version: 1\n#" + strings.Repeat("x", MaxRulesFileSize), "larger than 256 KiB", true},
	} {
		t.Run(name, func(t *testing.T) {
			f, problems := ParseRulesFile([]byte(tc.content))
			assert.Nil(t, f)
			require.NotEmpty(t, problems)
			assert.Contains(t, strings.Join(problems, "\n"), tc.problem)
			assert.NotContains(t, strings.Join(problems, "\n"), "git.Rules", "no Go type names")
			if tc.content != "" && name != "not yaml" && name != "two documents" {
				assert.Equal(t, tc.schema, schemaAccepts(t, rulesSchema(t), tc.content))
			}
		})
	}
}

// TestRulesFileSchemaFields keeps the JSON Schema in step with the Go types: every key the parser reads is in the
// schema, and the schema has no key the parser refuses.
func TestRulesFileSchemaFields(t *testing.T) {
	var schema map[string]any
	require.NoError(t, json.Unmarshal(RulesFileSchema, &schema))
	props := func(m map[string]any, path ...string) []string {
		for _, p := range path {
			m = m[p].(map[string]any)
		}
		var keys []string
		for k := range m["properties"].(map[string]any) {
			keys = append(keys, k)
		}
		return keys
	}
	tags := func(v any) []string {
		var keys []string
		typ := reflect.TypeOf(v)
		for f := range typ.Fields() {
			keys = append(keys, f.Tag.Get("yaml"))
		}
		return keys
	}
	assert.ElementsMatch(t, tags(RulesFile{}), props(schema))
	assert.ElementsMatch(t, tags(RulesBranch{}), props(schema, "properties", "branches", "items"))
	assert.ElementsMatch(t, tags(RulesChecks{}), props(schema, "properties", "branches", "items", "properties", "checks"))
	assert.ElementsMatch(t, tags(RulesReviewers{}), props(schema, "properties", "defaultReviewers", "items"))
}

func TestRulesFileApplyTo(t *testing.T) {
	f, problems := ParseRulesFile([]byte(`version: 1
branches:
  - match: "release/*"
    checks: {minApprovals: 1, codeOwnerApprovals: 2, buildsGreen: {required: [ci/a]}, resetApprovals: codeOwners}
  - match: "release/**"
    checks: {minApprovals: 3, requireHumanApproval: true, buildsGreen: true, resetApprovals: always, tasksResolved: true}
  - match: "regex:release/1\\.[0-9]+"
    checks: {codeOwnerApprovals: 1, resetApprovals: diff, noNeedsWork: true}
  - match: main
    checks: {minApprovals: 9}
`))
	require.Empty(t, problems)

	pb := &ProtectedBranch{}
	require.True(t, f.applyTo(pb, "release/1.2"))
	// the strictest of every matching entry
	assert.Equal(t, int64(3), pb.RequiredApprovals)
	assert.True(t, pb.IgnoreBotApprovals)
	assert.True(t, pb.BlockOnIncompleteTasks)
	assert.True(t, pb.BlockOnRejectedReviews)
	assert.False(t, pb.BlockOnUnresolvedConversations)
	assert.True(t, pb.EnableStatusCheck)
	assert.Equal(t, []string{"ci/a", "*"}, pb.StatusCheckContexts)
	assert.True(t, pb.DismissStaleApprovals)
	assert.Equal(t, DismissApprovalsAlways, pb.DismissStaleApprovalsMode)
	require.Len(t, pb.rulesFileApprovals, 1)
	assert.Equal(t, int64(2), pb.rulesFileApprovals[0].RequiredCount)
	assert.True(t, pb.rulesFileApprovals[0].RequireCodeOwners)

	// a regular expression matches the whole name
	pb = &ProtectedBranch{}
	require.True(t, f.applyTo(pb, "release/1.2x"))
	assert.False(t, pb.BlockOnRejectedReviews)

	pb = &ProtectedBranch{}
	assert.False(t, f.applyTo(pb, "develop"))
	assert.Equal(t, &ProtectedBranch{}, pb)

	// a weaker reset mode never replaces a stricter one
	f, problems = ParseRulesFile([]byte("version: 1\nbranches:\n  - {match: main, checks: {resetApprovals: diff}}\n  - {match: main, checks: {resetApprovals: codeOwners}}\n"))
	require.Empty(t, problems)
	pb = &ProtectedBranch{}
	f.applyTo(pb, "main")
	assert.Equal(t, DismissApprovalsDiffChanged, pb.DismissStaleApprovalsMode)
	assert.True(t, pb.DismissStaleApprovals)
}
