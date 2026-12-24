// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConvertDevSensei has one case per row of the mapping table in docs/rules-file.md.
func TestConvertDevSensei(t *testing.T) {
	resolve := func(email string) (string, bool) { return "carol", email == "carol@example.com" }
	cases := []struct {
		name  string
		in    string
		out   string   // the rules file without its comments
		notes []string // "kind: at: text" prefixes, in order
	}{
		{
			name: "custom groups",
			in: `workflows:
  - conditions: ["destination = 'main'"]
    custom-attributes:
      custom-groups:
        web: ["alice", "@bob", "carol@example.com", "nobody@example.com", "@@core", "@@bitbucket-admins"]
        core: ["@erin", "@bob"]
        bad/name: ["@x"]
    actions:
      - add-reviewers: {members: ["@@web"]}
`,
			out: `version: 1
groups:
  core:
    - '@erin'
    - '@bob'
  web:
    - '@alice'
    - '@bob'
    - '@carol'
    - '@erin'
defaultReviewers:
  - target: main
    reviewers: ['@@web']
`,
			notes: []string{
				"not mapped: custom-groups.bad/name: a group name in a rules file is 1 to 64",
				"not mapped: custom-groups.web: nobody@example.com: no user has this e-mail address",
				"not mapped: custom-groups.web: @@bitbucket-admins is a Bitbucket or reviewer group",
			},
		},
		{
			name: "code owner rules",
			in: `workflows:
  - custom-attributes:
      codeowners:
        rules: |
          *          @alice
          frontend/  @@web
          !ci/x.yml
`,
			out:   "version: 1\n",
			notes: []string{"not mapped: workflows[0].custom-attributes.codeowners: 3 code owner rules: a rules file has no code owners"},
		},
		{
			name: "destination conditions",
			in: `workflows:
  - name: main and releases
    conditions:
      - or: ["destination = 'main'", "destination ~= 'release/*'", 'destination = "odd{name}"']
    merge-checks: [no-open-tasks]
  - name: again
    conditions: ["destination ~= 'release/*'"]
    merge-checks: [{minimum-approvals: 1}]
  - name: everywhere
    merge-checks: [{minimum-approvals: 1}]
  - name: not develop
    conditions: ["destination ~!= 'develop'"]
    merge-checks: [{minimum-approvals: 2}]
`,
			out: `version: 1
branches:
  - match: main
    checks:
      tasksResolved: true
  - match: '{release/*,**/release/*}'
    checks:
      minApprovals: 1
      tasksResolved: true
  - match: odd\{name\}
    checks:
      tasksResolved: true
  - match: '*'
    checks:
      minApprovals: 2
`,
			notes: []string{"approximated: workflows[3] (not develop).conditions: destination ~!= 'develop': the rules file can't express this condition, so the merge checks apply"},
		},
		{
			name: "minimum approvals",
			in:   "workflows:\n  - merge-checks:\n      - minimum-approvals: 2\n      - minimum-approvals: 3\n      - minimum-approvals: 0\n  - conditions: [\"destination = 'main'\"]\n    merge-checks: [{minimum-approvals: 150}]\n",
			out:  "version: 1\nbranches:\n  - match: '*'\n    checks:\n      minApprovals: 3\n  - match: main\n    checks:\n      minApprovals: 100\n",
			notes: []string{
				"not mapped: workflows[0].merge-checks[2].minimum-approvals: 0: must be a positive number",
				"approximated: workflows[1].merge-checks[0].minimum-approvals: 150 approvals became 100, the most a rules file asks",
			},
		},
		{
			name: "minimum successful builds",
			in:   "workflows:\n  - merge-checks: [{minimum-successful-builds: 1}]\n  - conditions: [\"destination = 'main'\"]\n    merge-checks: [{minimum-successful-builds: 3}]\n",
			out:  "version: 1\nbranches:\n  - match: '*'\n    checks:\n      buildsGreen: true\n  - match: main\n    checks:\n      buildsGreen: true\n",
			notes: []string{
				"approximated: workflows[1].merge-checks[0].minimum-successful-builds: 3 became buildsGreen: true",
			},
		},
		{
			name: "no open tasks",
			in:   "workflows:\n  - merge-checks: [no-open-tasks]\n",
			out:  "version: 1\nbranches:\n  - match: '*'\n    checks:\n      tasksResolved: true\n",
		},
		{
			name: "code owners check",
			in: `workflows:
  - merge-checks:
      - team-approval: {teams: all}
      - codeowners-check: |
          Check(@@web >= 2)
          Check(@@core >= 1) | Check(@@web >= 1)
          OverallCheck(2)
          AllGroupsCheck(1)
        fallback-owners: ["@alice"]
`,
			out: "version: 1\nbranches:\n  - match: '*'\n    checks:\n      codeOwnerApprovals: 2\n",
			notes: []string{
				"weaker until CODEOWNERS is written: workflows[0].merge-checks[1].codeowners-check: Check(@@web >= 2) became codeOwnerApprovals: 2",
				"not mapped: workflows[0].merge-checks[0].team-approval",
				"not mapped: workflows[0].merge-checks[1].codeowners-check: Check(@@core >= 1) | Check(@@web >= 1): only Check(@@group >= n) lines map",
				"not mapped: workflows[0].merge-checks[1].codeowners-check: OverallCheck(2)",
				"not mapped: workflows[0].merge-checks[1].codeowners-check: AllGroupsCheck(1)",
				"not mapped: workflows[0].merge-checks[1].fallback-owners: the rules file has no fallback owners",
			},
		},
		{
			name: "custom checks",
			in: `workflows:
  - merge-checks:
      - title: reviewed and green
        check:
          - count(approved-by) > 1
          - count(open-tasks) = 0
          - count(builds.failed) = 0
          - count(builds.in-progress) = 0
          - not(draft)
          - title ~!= '[block]*'
          - count(builds.successful) >= 4
`,
			out: "version: 1\nbranches:\n  - match: '*'\n    checks:\n      minApprovals: 2\n      buildsGreen: true\n      tasksResolved: true\n",
			notes: []string{
				"built in: workflows[0].merge-checks[0] (reviewed and green): not(draft)",
				"not mapped: workflows[0].merge-checks[0] (reviewed and green): title ~!= '[block]*': the rules file has no custom checks",
				"approximated: workflows[0].merge-checks[0] (reviewed and green): count(builds.successful) >= 4 became buildsGreen: true",
			},
		},
		{
			name: "add reviewers",
			in: `workflows:
  - conditions: ["destination = 'main'", "source ~= 'feature/*'"]
    custom-attributes:
      custom-groups: {web: ["@alice", "@bob"]}
    actions:
      - add-reviewers:
          members: ["@@web", "dave", "@dave", "@@bitbucket-group"]
          assignment-routing: {random: 1}
          assignment-limit: 3
          strategy: suggest-only
      - add-reviewers: {members: codeowners}
      - add-reviewers: {members: ["@erin"], assignment-routing: {least-busy: 1}}
`,
			out: `version: 1
groups:
  web:
    - '@alice'
    - '@bob'
defaultReviewers:
  - target: main
    source: '{feature/*,**/feature/*}'
    reviewers: ['@@web', '@dave']
    pick: {random: 1}
  - target: main
    source: '{feature/*,**/feature/*}'
    reviewers: ['@erin']
`,
			notes: []string{
				"not mapped: workflows[0].actions[0].add-reviewers.assignment-limit",
				"not mapped: workflows[0].actions[0].add-reviewers.members: @@bitbucket-group is a Bitbucket or reviewer group",
				"not mapped: workflows[0].actions[0].add-reviewers.strategy",
				"not mapped: workflows[0].actions[1].add-reviewers.members: codeowners: only a list of members maps",
				"not mapped: workflows[0].actions[1].add-reviewers: no reviewer can be named",
				"not mapped: workflows[0].actions[2].add-reviewers.assignment-routing.least-busy: only random routing maps",
			},
		},
		{
			name: "author conditions",
			in:   "workflows:\n  - conditions: [\"author != 'ci-bot'\"]\n    merge-checks: [{minimum-approvals: 1}]\n",
			out:  "version: 1\nbranches:\n  - match: '*'\n    checks:\n      minApprovals: 1\n",
			notes: []string{
				"not mapped: workflows[0].conditions: author != 'ci-bot': a condition on the author (for example to leave out bots) isn't mapped",
			},
		},
		{
			name: "features without a target",
			in: `includes: [other.yaml]
run-schedule: "0 * * * *"
workflows:
  - name: misc
    retrigger-on: [push]
    custom-attributes: {jira-project: ABC}
    merge-checks:
      - team-approval: {teams: all, approvals: 2}
    actions:
      - add-comment: {text: hi}
      - add-checklist: {items: [a]}
      - decline: {}
      - suggest-description: {}
      - schedule-auto-merge: {}
      - unapprove: {}
      - add-watchers: {members: ["@alice"]}
`,
			out: "version: 1\n",
			notes: []string{
				"not mapped: includes: the rules file has no includes",
				"not mapped: run-schedule: the rules file has no run-schedule",
				"not mapped: workflows[0] (misc).retrigger-on",
				"not mapped: workflows[0] (misc).custom-attributes.jira-project: unknown custom attribute",
				"not mapped: workflows[0] (misc).merge-checks[0].team-approval",
				"not mapped: workflows[0] (misc).actions[0].add-comment",
				"not mapped: workflows[0] (misc).actions[1].add-checklist",
				"not mapped: workflows[0] (misc).actions[2].decline",
				"not mapped: workflows[0] (misc).actions[3].suggest-description",
				"not mapped: workflows[0] (misc).actions[4].schedule-auto-merge",
				"not mapped: workflows[0] (misc).actions[5].unapprove",
				"not mapped: workflows[0] (misc).actions[6].add-watchers",
			},
		},
		{
			name: "unknown keys and anchors",
			in: `shared:
  checks: &checks
    - minimum-approvals: 1
    - labels-check: [x]
labels: [a]
workflows:
  - name: "evil\nname\x1b[2J"
    colour: red
    merge-checks: *checks
    actions: [frobnicate]
`,
			out: "version: 1\nbranches:\n  - match: '*'\n    checks:\n      minApprovals: 1\n",
			notes: []string{
				"not mapped: labels: unknown key",
				"not mapped: workflows[0] (evil name?[2J).colour: unknown key",
				"not mapped: workflows[0] (evil name?[2J).merge-checks[1].labels-check: unknown merge check",
				"not mapped: workflows[0] (evil name?[2J).actions[0]: unknown action frobnicate",
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, notes, err := ConvertDevSensei([]byte(c.in), resolve)
			require.NoError(t, err)
			_, problems := ParseRulesFile(out)
			require.Empty(t, problems)
			var body, comments []string
			for line := range strings.Lines(string(out)) {
				if strings.HasPrefix(line, "#") {
					comments = append(comments, line)
				} else {
					body = append(body, line)
				}
			}
			assert.Equal(t, c.out, strings.Join(body, ""))
			require.Len(t, notes, len(c.notes), "%v", notes)
			require.Len(t, comments, len(notes)+1)
			for i, want := range c.notes {
				assert.True(t, strings.HasPrefix(notes[i].String(), want), "got %q, want %q", notes[i].String(), want)
				assert.Equal(t, "# - "+notes[i].String()+"\n", comments[i+1])
			}
		})
	}

	// convert converts in, which must succeed, and returns the rules file and the notes as text
	convert := func(t *testing.T, in string) (*RulesFile, []string) {
		t.Helper()
		out, notes, err := ConvertDevSensei([]byte(in), resolve)
		require.NoError(t, err)
		f, problems := ParseRulesFile(out)
		require.Empty(t, problems)
		texts := make([]string, 0, len(notes))
		for _, n := range notes {
			texts = append(texts, n.String())
		}
		return f, texts
	}

	t.Run("Bitbucket patterns match a suffix of the ref", func(t *testing.T) {
		f, _ := convert(t, `workflows:
  - conditions: ["destination ~= 'hotfix-*'"]
    merge-checks: [{minimum-approvals: 1}]
  - conditions: ["destination ~= 'feature/*'"]
    merge-checks: [{minimum-approvals: 2}]
  - conditions: ["destination ~= 'release/'"]
    merge-checks: [{minimum-approvals: 3}]
  - conditions: ["destination ~= 'x[1]\\y'"]
    merge-checks: [{minimum-approvals: 4}]
  - conditions: ["destination ~= 'main'", "source ~= 'feature/*'"]
    actions: [{add-reviewers: {members: ["@alice"]}}]
`)
		require.Len(t, f.Branches, 4)
		for i, c := range []struct{ match, miss []string }{
			{match: []string{"hotfix-1", "team/hotfix-1"}, miss: []string{"hotfix", "hotfix-1/x"}},
			{match: []string{"feature/x", "team/feature/x"}, miss: []string{"feature/x/y", "features/x"}},
			{match: []string{"release/1.0", "release/a/b", "team/release/1"}, miss: []string{"releases/1", "release-1"}},
			{match: []string{`x[1]\y`, `team/x[1]\y`}, miss: []string{"x1y", `x1\y`}},
		} {
			for _, b := range c.match {
				assert.True(t, matchesBranch(f.Branches[i].Match, b), "%s should match %s", f.Branches[i].Match, b)
			}
			for _, b := range c.miss {
				assert.False(t, matchesBranch(f.Branches[i].Match, b), "%s should not match %s", f.Branches[i].Match, b)
			}
		}
		require.Len(t, f.DefaultReviewers, 1)
		source := &ApprovalRule{SourceBranchPattern: f.DefaultReviewers[0].Source}
		assert.True(t, source.MatchesSourceBranch("team/feature/x"))
		assert.False(t, source.MatchesSourceBranch("team/bugfix/x"))
	})

	t.Run("a destination that can't be mapped keeps the checks on every branch", func(t *testing.T) {
		f, notes := convert(t, `workflows:
  - conditions:
      - or: ["destination = 'main'", "destination ~= 'refs/tags/*'"]
    merge-checks: [{minimum-approvals: 2}]
`)
		require.Len(t, f.Branches, 2)
		assert.Equal(t, "main", f.Branches[0].Match)
		assert.Equal(t, "*", f.Branches[1].Match)
		assert.EqualValues(t, 2, f.Branches[1].Checks.MinApprovals)
		assert.Equal(t, []string{"approximated: workflows[0].conditions: destination ~= 'refs/tags/*': no branch pattern stands for this destination, so the workflow applies to every branch"}, notes)
	})

	t.Run("every key of a merge check", func(t *testing.T) {
		f, notes := convert(t, `workflows:
  - merge-checks:
      - {minimum-approvals: 2, minimum-successful-builds: 1, frobnicate: 1}
      - {title: only a title}
      - {title: odd, check: {a: 1}}
      - {title: exact, check: ["count(approved-by) = 3"]}
`)
		require.Len(t, f.Branches, 1)
		assert.EqualValues(t, 3, f.Branches[0].Checks.MinApprovals)
		assert.True(t, f.Branches[0].Checks.BuildsGreen.Enabled)
		assert.Equal(t, []string{
			"not mapped: workflows[0].merge-checks[0].frobnicate: unknown merge check",
			"not mapped: workflows[0].merge-checks[1].title: only a title: a custom check without a check list",
			"not mapped: workflows[0].merge-checks[2].check: a: 1: a custom check must be a list of conditions",
			"approximated: workflows[0].merge-checks[3] (exact): count(approved-by) = 3 became minApprovals: 3: more approvals don't block the merge",
		}, notes)
	})

	t.Run("destinations joined with and in a mapping", func(t *testing.T) {
		_, notes := convert(t, "workflows:\n  - conditions: {and: [\"destination = 'a'\", \"destination = 'b'\"]}\n    merge-checks: [no-open-tasks]\n")
		assert.Equal(t, []string{"approximated: workflows[0].conditions: several destination conditions joined with and; each pattern gets the workflow's rules"}, notes)
	})

	t.Run("notes are deduplicated and capped, and the result stays small", func(t *testing.T) {
		var in strings.Builder
		in.WriteString("shared:\n  actions: &actions [")
		for i := range 200 {
			fmt.Fprintf(&in, "frob%d, ", i)
		}
		in.WriteString("]\nworkflows:\n")
		for i := range 200 {
			fmt.Fprintf(&in, "  - {name: w%d, actions: *actions, conditions: [\"author = 'x'\"], merge-checks: [no-open-tasks]}\n", i)
		}
		in.WriteString("  - {custom-attributes: {custom-groups: {web: [\"@@bb\", \"@@bb\", \"@x\"]}}}\n") // the same note twice
		out, notes, err := ConvertDevSensei([]byte(in.String()), nil)
		require.NoError(t, err)
		assert.LessOrEqual(t, len(out), MaxRulesFileSize)
		_, problems := ParseRulesFile(out)
		require.Empty(t, problems)
		require.Len(t, notes, MaxDevSenseiNotes+1)
		assert.Equal(t, fmt.Sprintf("not mapped: devsensei.yaml: … and %d more parts not mapped exactly; fix the ones above and convert again to see them", 200*201+1-MaxDevSenseiNotes), notes[MaxDevSenseiNotes].String())
	})

	t.Run("invalid input", func(t *testing.T) {
		for in, want := range map[string]string{
			"":                           "not a mapping",
			"- a":                        "not a mapping",
			"workflows: {a: 1}":          "workflows must be a list",
			"workflows: [":               "devsensei.yaml:",
			strings.Repeat("#", 300<<10): "larger than",
		} {
			_, _, err := ConvertDevSensei([]byte(in), nil)
			require.ErrorContains(t, err, want)
		}
		_, _, err := ConvertDevSensei([]byte("a: &a [x, x, x, x, x, x, x, x, x, x]\nb: &b [*a, *a, *a, *a, *a, *a, *a, *a, *a, *a]\nc: &c [*b, *b, *b, *b, *b, *b, *b, *b, *b, *b]\nd: &d [*c, *c, *c, *c, *c, *c, *c, *c, *c, *c]\ne: &e [*d, *d, *d, *d, *d, *d, *d, *d, *d, *d]\nf: &f [*e, *e, *e, *e, *e, *e, *e, *e, *e, *e]\ng: &g [*f, *f, *f, *f, *f, *f, *f, *f, *f, *f]\n"), nil)
		require.ErrorContains(t, err, "excessive aliasing")
	})

	t.Run("a result the rules file refuses", func(t *testing.T) {
		var in strings.Builder
		in.WriteString("workflows:\n")
		for i := range 101 {
			in.WriteString("  - conditions: [\"destination = 'b" + strings.Repeat("x", i) + "'\"]\n    merge-checks: [no-open-tasks]\n")
		}
		_, _, err := ConvertDevSensei([]byte(in.String()), nil)
		require.ErrorContains(t, err, "branches: more than 100 entries")
	})
}
