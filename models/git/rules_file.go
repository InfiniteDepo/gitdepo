// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	_ "embed"

	linearglob "forgejo.org/modules/glob"

	"go.yaml.in/yaml/v3"
)

// RulesFilePath is the rules file of a repository. A pull request follows the file of its target branch, or of the
// default branch when the target branch has none (see GetPullRequestRules), never the file of its own head.
const RulesFilePath = ".gitdepo/rules.yaml"

// Limits of a rules file.
const (
	MaxRulesFileSize  = 256 << 10
	maxRulesEntries   = 100 // branches, defaultReviewers and groups
	maxRulesNames     = 100 // members of a group, reviewers of an entry, required builds, paths
	maxRulesReviewers = 200 // distinct users and teams named in groups and defaultReviewers, so resolving them stays cheap
	maxRulesApprovals = 100
	maxRulesPattern   = 255 // bytes of a branch pattern or a build name
)

// RulesFile is version 1 of the rules file. It can only add requirements to the branch rules set in the UI, never
// remove them: see GetPullRequestRules.
type RulesFile struct {
	Version int `yaml:"version"`
	// named lists of "@user" and "@org/team", used as "@@name" in reviewers
	Groups           map[string][]string `yaml:"groups"`
	Branches         []RulesBranch       `yaml:"branches"`
	DefaultReviewers []RulesReviewers    `yaml:"defaultReviewers"`
}

// RulesBranch sets the checks of pull requests into the branches Match names. Every matching entry applies.
type RulesBranch struct {
	Match  string      `yaml:"match"` // a branch name, a glob as in branch rules, or "regex:" and a regular expression
	Checks RulesChecks `yaml:"checks"`
}

// RulesChecks are the checks a pull request must pass to be merged.
type RulesChecks struct {
	MinApprovals          int64        `yaml:"minApprovals"`
	CodeOwnerApprovals    int64        `yaml:"codeOwnerApprovals"`   // approvals, and every changed file with code owners approved by one
	RequireHumanApproval  bool         `yaml:"requireHumanApproval"` // approvals of bot accounts don't count
	BuildsGreen           *RulesBuilds `yaml:"buildsGreen"`
	NoNeedsWork           bool         `yaml:"noNeedsWork"`           // no review requests changes
	TasksResolved         bool         `yaml:"tasksResolved"`         // every task of the pull request is done
	ConversationsResolved bool         `yaml:"conversationsResolved"` // every code conversation is resolved
	UpToDate              bool         `yaml:"upToDate"`              // the head branch is not behind the target
	ResetApprovals        string       `yaml:"resetApprovals"`        // "", diff, always or codeOwners
}

// RulesBuilds is `buildsGreen: true` (every build of the head commit succeeded, and there is one) or
// `buildsGreen: {required: [names]}` (those builds succeeded; a name can be a glob).
type RulesBuilds struct {
	Enabled  bool
	Required []string
}

// UnmarshalYAML reads a boolean or a mapping with the one key "required".
func (b *RulesBuilds) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		return n.Decode(&b.Enabled)
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: buildsGreen must be true, false or a mapping with required", n.Line)
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value != "required" {
			return fmt.Errorf("line %d: field %s not found in buildsGreen", n.Content[i].Line, n.Content[i].Value)
		}
		if err := n.Content[i+1].Decode(&b.Required); err != nil {
			return err
		}
	}
	b.Enabled = true
	return nil
}

// RulesReviewers asks reviewers for a review when a pull request into Target opens, is retargeted, or starts to
// change a file of Paths. Reviews requested this way are advisory: they never block a merge.
type RulesReviewers struct {
	Target    string     `yaml:"target"`    // as RulesBranch.Match
	Source    string     `yaml:"source"`    // a glob over the head branch, empty for any
	Paths     []string   `yaml:"paths"`     // globs over the changed files, empty for any
	Reviewers []string   `yaml:"reviewers"` // "@user", "@org/team" or "@@group"
	Pick      *RulesPick `yaml:"pick"`      // nil asks everyone
}

// RulesPick asks only Random of the reviewers (members of a team count one by one), chosen at random.
type RulesPick struct {
	Random int `yaml:"random"`
}

var (
	rulesGroupName = regexp.MustCompile(`\A[A-Za-z0-9_.-]{1,64}\z`)
	rulesUserName  = regexp.MustCompile(`\A@[A-Za-z0-9_.-]{1,40}\z`)
	rulesTeamName  = regexp.MustCompile(`\A@[A-Za-z0-9_.-]{1,40}/[A-Za-z0-9_.-]{1,255}\z`)
	yamlTypeName   = regexp.MustCompile(` in type [A-Za-z0-9_.*\[\]]+`)
)

// ParseRulesFile reads and checks a rules file. A file with problems is invalid as a whole: the problems are
// written for the people who edit the file and hold no data from anywhere else.
func ParseRulesFile(content []byte) (*RulesFile, []string) {
	if len(content) > MaxRulesFileSize {
		return nil, []string{fmt.Sprintf("the file is larger than %d KiB", MaxRulesFileSize>>10)}
	}
	dec := yaml.NewDecoder(bytes.NewReader(content))
	dec.KnownFields(true)
	f := &RulesFile{}
	if err := dec.Decode(f); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, []string{"the file is empty"}
		}
		if typeErr, ok := errors.AsType[*yaml.TypeError](err); ok {
			problems := make([]string, 0, len(typeErr.Errors))
			for _, e := range typeErr.Errors {
				problems = append(problems, yamlTypeName.ReplaceAllString(e, ""))
			}
			return nil, problems
		}
		return nil, []string{strings.TrimPrefix(err.Error(), "yaml: ")}
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, []string{"the file must hold one YAML document"}
	}
	if problems := f.validate(); len(problems) > 0 {
		return nil, problems
	}
	return f, nil
}

func (f *RulesFile) validate() (problems []string) {
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	if f.Version != 1 {
		add("version: must be 1")
	}
	if len(f.Groups) > maxRulesEntries {
		add("groups: more than %d groups", maxRulesEntries)
	}
	// every user and team the file names, each looked up once when reviews are requested
	names := map[string]bool{}
	for _, name := range sortedKeys(f.Groups) {
		if !rulesGroupName.MatchString(name) {
			add("groups.%q: a group name is 1 to 64 letters, digits, '_', '.' or '-'", name)
		}
		members := f.Groups[name]
		if len(members) == 0 || len(members) > maxRulesNames {
			add("groups.%s: a group has 1 to %d members", name, maxRulesNames)
		}
		seen := map[string]bool{}
		for _, m := range members {
			if !rulesUserName.MatchString(m) && !rulesTeamName.MatchString(m) {
				add("groups.%s: %q is no \"@user\" or \"@org/team\"", name, m)
			} else if seen[strings.ToLower(m)] {
				add("groups.%s: %q is listed twice", name, m)
			}
			seen[strings.ToLower(m)] = true
			names[strings.ToLower(m)] = true
		}
	}

	if len(f.Branches) > maxRulesEntries {
		add("branches: more than %d entries", maxRulesEntries)
	}
	for i, b := range f.Branches {
		at := fmt.Sprintf("branches[%d]", i)
		if err := validateBranchPattern(b.Match); err != nil {
			add("%s.match: %v", at, err)
		}
		c := b.Checks
		if c.MinApprovals < 0 || c.MinApprovals > maxRulesApprovals {
			add("%s.checks.minApprovals: must be 0 to %d", at, maxRulesApprovals)
		}
		if c.CodeOwnerApprovals < 0 || c.CodeOwnerApprovals > maxRulesApprovals {
			add("%s.checks.codeOwnerApprovals: must be 0 to %d", at, maxRulesApprovals)
		}
		if _, ok := rulesResetModes[c.ResetApprovals]; !ok {
			add("%s.checks.resetApprovals: must be diff, always or codeOwners", at)
		}
		if c.BuildsGreen != nil {
			if len(c.BuildsGreen.Required) > maxRulesNames {
				add("%s.checks.buildsGreen.required: more than %d builds", at, maxRulesNames)
			}
			for _, name := range c.BuildsGreen.Required {
				if name == "" || len(name) > maxRulesPattern || hasControl(name) {
					add("%s.checks.buildsGreen.required: %q must be 1 to %d characters, without control characters", at, name, maxRulesPattern)
				} else if _, err := linearglob.CompileExact(name); err != nil {
					add("%s.checks.buildsGreen.required: %q: %v", at, name, err)
				}
			}
		}
	}

	if len(f.DefaultReviewers) > maxRulesEntries {
		add("defaultReviewers: more than %d entries", maxRulesEntries)
	}
	for i, r := range f.DefaultReviewers {
		at := fmt.Sprintf("defaultReviewers[%d]", i)
		if err := validateBranchPattern(r.Target); err != nil {
			add("%s.target: %v", at, err)
		}
		if r.Source != "" {
			if err := ValidateGlobPattern(r.Source, '/'); err != nil {
				add("%s.source: %v", at, err)
			}
		}
		if len(r.Paths) > maxRulesNames {
			add("%s.paths: more than %d paths", at, maxRulesNames)
		}
		for _, p := range r.Paths {
			if strings.TrimSpace(p) == "" || strings.Contains(p, ";") {
				add("%s.paths: %q must not be empty or hold ';'", at, p)
			} else if err := ValidateGlobPattern(strings.ToLower(p), '.', '/'); err != nil {
				add("%s.paths: %q: %v", at, p, err)
			}
		}
		if len(r.Reviewers) == 0 || len(r.Reviewers) > maxRulesNames {
			add("%s.reviewers: 1 to %d reviewers", at, maxRulesNames)
		}
		seen := map[string]bool{}
		for _, name := range r.Reviewers {
			if seen[strings.ToLower(name)] {
				add("%s.reviewers: %q is listed twice", at, name)
			}
			seen[strings.ToLower(name)] = true
			if group, ok := strings.CutPrefix(name, "@@"); ok {
				if _, ok := f.Groups[group]; !ok {
					add("%s.reviewers: the group %q is not in groups", at, group)
				}
			} else if !rulesUserName.MatchString(name) && !rulesTeamName.MatchString(name) {
				add("%s.reviewers: %q is no \"@user\", \"@org/team\" or \"@@group\"", at, name)
			} else {
				names[strings.ToLower(name)] = true
			}
		}
		if r.Pick != nil && (r.Pick.Random < 1 || r.Pick.Random > maxRulesNames) {
			add("%s.pick.random: must be 1 to %d", at, maxRulesNames)
		}
	}
	if len(names) > maxRulesReviewers {
		add("groups and defaultReviewers: more than %d different users and teams", maxRulesReviewers)
	}
	return problems
}

var rulesResetModes = map[string]string{
	"":           "",
	"diff":       DismissApprovalsDiffChanged,
	"always":     DismissApprovalsAlways,
	"codeOwners": DismissApprovalsCodeOwners,
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func validateBranchPattern(pattern string) error {
	if pattern == "" || len(pattern) > maxRulesPattern || hasControl(pattern) {
		return fmt.Errorf("must be 1 to %d characters, without control characters", maxRulesPattern)
	}
	if expr, ok := strings.CutPrefix(pattern, "regex:"); ok {
		_, err := regexp.Compile(expr)
		return err
	}
	_, err := linearglob.CompileExact(pattern, '/')
	return err
}

// matchesBranch reports whether pattern (checked by validateBranchPattern) names branch, as a branch rule would.
func matchesBranch(pattern, branch string) bool {
	if expr, ok := strings.CutPrefix(pattern, "regex:"); ok {
		re, err := regexp.Compile(`\A(?:` + expr + `)\z`)
		return err == nil && re.MatchString(branch)
	}
	return (&ProtectedBranch{RuleName: pattern}).Match(branch)
}

// RulesFileSchema is the JSON Schema of version 1 of the rules file, for editors.
//
//go:embed rules_file_schema.json
var RulesFileSchema []byte
