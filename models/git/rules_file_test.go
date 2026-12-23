// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"bytes"
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/json"

	"code.forgejo.org/xorm/xorm/contexts"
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

// manyGroups returns n groups of size distinct users each, as YAML flow mapping entries.
func manyGroups(n, size int) string {
	var groups []string
	for g := range n {
		var members []string
		for m := range size {
			members = append(members, fmt.Sprintf("'@u%d-%d'", g, m))
		}
		groups = append(groups, fmt.Sprintf("g%d: [%s]", g, strings.Join(members, ", ")))
	}
	return strings.Join(groups, ", ")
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
		"twice in group": {"version: 1\ngroups: {g: ['@a', '@A']}", `groups.g: "@A" is listed twice`, true},
		"twice in entry": {"version: 1\ngroups: {g: ['@a']}\ndefaultReviewers: [{target: main, reviewers: ['@@g', '@b', '@@g']}]", `defaultReviewers[0].reviewers: "@@g" is listed twice`, false},
		"too many names": {"version: 1\ngroups: {" + manyGroups(3, 100) + "}", "more than 200 different users and teams", true},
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

type countingHook struct{ n *atomic.Int64 }

func (h countingHook) BeforeProcess(c *contexts.ContextHook) (context.Context, error) {
	h.n.Add(1)
	return db.TracingHook{}.BeforeProcess(c) // xorm keeps the context of the last hook, and db.TracingHook needs its own
}

func (countingHook) AfterProcess(*contexts.ContextHook) error { return nil }

var (
	queryCount     atomic.Int64
	queryCountOnce sync.Once
)

// countQueries returns the number of queries f runs.
func countQueries(t *testing.T, f func()) int64 {
	t.Helper()
	queryCountOnce.Do(func() {
		engine, err := db.GetMasterEngine(db.GetEngine(db.DefaultContext))
		require.NoError(t, err)
		engine.AddHook(countingHook{&queryCount})
	})
	before := queryCount.Load()
	f()
	return queryCount.Load() - before
}

// Reviewer names cost a lookup each, so only review requests resolve them, and each distinct name once.
func TestRulesFileReviewersResolvedLazily(t *testing.T) {
	require.NoError(t, unittest.PrepareTestDatabase())
	ctx := t.Context()
	repo := unittest.AssertExistsAndLoadBean(t, &repo_model.Repository{ID: 1})
	require.NoError(t, repo.LoadOwner(ctx))

	f, problems := ParseRulesFile([]byte(`version: 1
groups:
  g: ["@user2", "@user4", "@nobody", "@USER4x"]
branches:
  - match: main
    checks: {minApprovals: 1}
defaultReviewers:
  - {target: main, reviewers: ["@@g"]}
  - {target: main, reviewers: ["@@g", "@user2"]}
  - {target: main, paths: ["docs/**"], reviewers: ["@@g"]}
  - {target: other, reviewers: ["@user5"]}
`))
	require.Empty(t, problems)

	var pb *ProtectedBranch
	assert.Zero(t, countQueries(t, func() { pb = rulesFileRule(repo, "main", "main", f, nil) }), "the rule needs no lookups")
	rules, err := pb.ApprovalRules(ctx)
	require.NoError(t, err)
	assert.Empty(t, rules, "merge checks and pages see no reviewer rules")

	var reviewRules []*ApprovalRule
	queries := countQueries(t, func() {
		reviewRules, err = pb.RulesFileReviewRules(ctx)
		require.NoError(t, err)
	})
	assert.EqualValues(t, 4, queries, "one lookup per distinct name")
	require.Len(t, reviewRules, 3)
	for _, r := range reviewRules {
		assert.True(t, r.RequestReviews)
		assert.Equal(t, []int64{2, 4}, r.UserIDs)
	}
	assert.Equal(t, "docs/**", reviewRules[2].PathPatterns)

	// a branch only defaultReviewers name gets a rule that checks nothing, and one no entry names gets none
	pb = rulesFileRule(repo, "other", "main", f, nil)
	require.NotNil(t, pb)
	assert.Zero(t, pb.RequiredApprovals)
	assert.Nil(t, rulesFileRule(repo, "none", "main", f, nil))
}
