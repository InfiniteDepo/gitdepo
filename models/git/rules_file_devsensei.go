// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"bytes"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"forgejo.org/modules/util"

	"go.yaml.in/yaml/v3"
)

// DevSenseiPath is where DevSensei (formerly Code Owners for Bitbucket) keeps its workflows: the repository root.
const DevSenseiPath = "devsensei.yaml"

// Kinds of a DevSenseiNote.
const (
	DevSenseiNotMapped    = "not mapped"   // left out of the rules file
	DevSenseiApproximated = "approximated" // mapped to something close, stricter or broader where it can't be exact
	DevSenseiBuiltIn      = "built in"     // gitdepo does it without a rule
	// mapped to a check that is weaker than DevSensei's until the repository has a CODEOWNERS file; listed first
	DevSenseiWeaker = "weaker until CODEOWNERS is written"
)

// DevSenseiNote is a part of a devsensei.yaml the rules file doesn't express exactly. At names where it is (a path
// into the file), Text says what happened; both quote the file, so show them only to people who can read it.
type DevSenseiNote struct {
	At   string
	Kind string
	Text string
}

func (n DevSenseiNote) String() string {
	return n.Kind + ": " + n.At + ": " + n.Text
}

const maxDevSenseiQuote = 200 // bytes of the file quoted in a note

var (
	// destination = 'main', source ~= "feature/*", author != bot ...
	devSenseiCompare = regexp.MustCompile(`\A\s*([a-z][a-z0-9.-]*)\s*(~!=|~=|!=|=)\s*(?:'([^']*)'|"([^"]*)"|([^\s'"]+))\s*\z`)
	// count(approved-by) >= 2, count(builds.failed) = 0
	devSenseiCount = regexp.MustCompile(`\A\s*count\(\s*([a-z][a-z0-9.-]*)\s*\)\s*(>=|>|=)\s*(\d{1,4})\s*\z`)
	// Check(@@backend >= 2)
	devSenseiOwnerCheck = regexp.MustCompile(`\A\s*Check\(\s*@@([A-Za-z0-9_.-]+)\s*>=\s*(\d{1,4})\s*\)\s*\z`)
	devSenseiNotCall    = regexp.MustCompile(`\A\s*not\(\s*(draft|conflicts|conflicted)\s*\)\s*\z`)
)

// devSenseiNotMappedActions are the DevSensei actions the rules file has nothing for.
var devSenseiNotMappedActions = map[string]bool{
	"add-watchers": true, "unapprove": true, "add-comment": true, "add-comment-on-files": true, "add-checklist": true,
	"decline": true, "suggest-description": true, "schedule-auto-merge": true,
}

// ConvertDevSensei turns a devsensei.yaml into a rules file (version 1), and lists every part it couldn't map
// exactly; nothing is left out without a note. resolveEmail names the user of an e-mail address (nil: none can be).
// The result holds the notes as comments, and is checked with ParseRulesFile.
func ConvertDevSensei(content []byte, resolveEmail func(email string) (string, bool)) ([]byte, []DevSenseiNote, error) {
	if len(content) > MaxRulesFileSize {
		return nil, nil, fmt.Errorf("%s is larger than %d KiB", DevSenseiPath, MaxRulesFileSize>>10)
	}
	var doc any
	if err := yaml.Unmarshal(content, &doc); err != nil { // expands the anchors of shared:
		return nil, nil, fmt.Errorf("%s: %s", DevSenseiPath, strings.TrimPrefix(err.Error(), "yaml: "))
	}
	top, ok := doc.(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("%s: not a mapping", DevSenseiPath)
	}
	c := &devSenseiConverter{resolveEmail: resolveEmail, branches: map[string]*RulesChecks{}, rawGroups: map[string][]any{}, groups: map[string][]string{}}
	for _, key := range sortedKeys(top) {
		switch key {
		case "workflows":
		case "shared": // anchors, expanded where they are used
		case "includes", "run-schedule":
			c.note(key, DevSenseiNotMapped, "the rules file has no %s", key)
		default:
			c.note(key, DevSenseiNotMapped, "unknown key")
		}
	}
	workflows, ok := top["workflows"].([]any)
	if !ok {
		if top["workflows"] != nil {
			return nil, nil, fmt.Errorf("%s: workflows must be a list", DevSenseiPath)
		}
		c.note("workflows", DevSenseiNotMapped, "the file has no workflows")
	}
	// groups first: every workflow can use the custom groups of any other
	for i, w := range workflows {
		if m, ok := w.(map[string]any); ok {
			c.collectGroups(fmt.Sprintf("workflows[%d]", i), m)
		}
	}
	c.resolveGroups()
	for i, w := range workflows {
		at := fmt.Sprintf("workflows[%d]", i)
		m, ok := w.(map[string]any)
		if !ok {
			c.note(at, DevSenseiNotMapped, "a workflow must be a mapping")
			continue
		}
		if name, ok := m["name"].(string); ok && name != "" {
			at += " (" + name + ")"
		}
		c.workflow(at, m)
	}

	out := devSenseiRulesFile{Version: 1, Groups: map[string][]string{}}
	out.DefaultReviewers = c.reviewers
	maps.Copy(out.Groups, c.groups)
	for _, match := range c.order {
		checks := c.branches[match]
		if *checks != (RulesChecks{}) {
			out.Branches = append(out.Branches, devSenseiBranch{Match: match, Checks: devSenseiChecks{
				MinApprovals:       checks.MinApprovals,
				CodeOwnerApprovals: checks.CodeOwnerApprovals,
				BuildsGreen:        checks.BuildsGreen != nil,
				TasksResolved:      checks.TasksResolved,
			}})
		}
	}
	var body bytes.Buffer
	enc := yaml.NewEncoder(&body)
	enc.SetIndent(2)
	if err := enc.Encode(out); err != nil {
		return nil, nil, err
	}
	notes := devSenseiNotes(c.notes)
	var buf bytes.Buffer
	buf.WriteString("# Converted from " + DevSenseiPath + ". Check it, and the notes below, before you rely on it.\n")
	for _, n := range notes {
		buf.WriteString("# - " + n.String() + "\n")
	}
	buf.Write(body.Bytes())
	if buf.Len() > MaxRulesFileSize {
		return nil, notes, fmt.Errorf("the converted rules file is larger than %d KiB", MaxRulesFileSize>>10)
	}
	if _, problems := ParseRulesFile(buf.Bytes()); len(problems) > 0 {
		return nil, notes, fmt.Errorf("the converted rules file is invalid: %s", strings.Join(problems, "; "))
	}
	return buf.Bytes(), notes, nil
}

// MaxDevSenseiNotes is the number of notes a conversion lists; the rest are counted in a last note.
const MaxDevSenseiNotes = 200

// devSenseiNotes drops repeated notes, puts the ones that leave a check weaker first, and keeps at most
// MaxDevSenseiNotes of them.
func devSenseiNotes(all []DevSenseiNote) []DevSenseiNote {
	seen := map[DevSenseiNote]bool{}
	notes := make([]DevSenseiNote, 0, min(len(all), MaxDevSenseiNotes+1))
	more := 0
	for _, weaker := range []bool{true, false} {
		for _, n := range all {
			if (n.Kind == DevSenseiWeaker) != weaker || seen[n] {
				continue
			}
			seen[n] = true
			if len(notes) < MaxDevSenseiNotes {
				notes = append(notes, n)
			} else {
				more++
			}
		}
	}
	if more > 0 {
		notes = append(notes, DevSenseiNote{At: DevSenseiPath, Kind: DevSenseiNotMapped, Text: fmt.Sprintf("… and %d more parts not mapped exactly; fix the ones above and convert again to see them", more)})
	}
	return notes
}

// devSenseiRulesFile is RulesFile for output: only what the conversion sets, with flow lists.
type devSenseiRulesFile struct {
	Version          int                  `yaml:"version"`
	Groups           map[string][]string  `yaml:"groups,omitempty"`
	Branches         []devSenseiBranch    `yaml:"branches,omitempty"`
	DefaultReviewers []devSenseiReviewers `yaml:"defaultReviewers,omitempty"`
}

type devSenseiBranch struct {
	Match  string          `yaml:"match"`
	Checks devSenseiChecks `yaml:"checks"`
}

type devSenseiChecks struct {
	MinApprovals       int64 `yaml:"minApprovals,omitempty"`
	CodeOwnerApprovals int64 `yaml:"codeOwnerApprovals,omitempty"`
	BuildsGreen        bool  `yaml:"buildsGreen,omitempty"`
	TasksResolved      bool  `yaml:"tasksResolved,omitempty"`
}

type devSenseiReviewers struct {
	Target    string     `yaml:"target"`
	Source    string     `yaml:"source,omitempty"`
	Reviewers []string   `yaml:"reviewers,flow"`
	Pick      *RulesPick `yaml:"pick,omitempty,flow"`
}

type devSenseiConverter struct {
	resolveEmail func(string) (string, bool)
	notes        []DevSenseiNote
	rawGroups    map[string][]any    // custom groups as written, by name
	groups       map[string][]string // custom groups as "@user" lists, without the ones that end up empty
	order        []string            // branch patterns, first seen first
	branches     map[string]*RulesChecks
	reviewers    []devSenseiReviewers
}

func (c *devSenseiConverter) note(at, kind, format string, args ...any) {
	text := format
	if len(args) > 0 {
		text = fmt.Sprintf(format, args...)
	}
	c.notes = append(c.notes, DevSenseiNote{At: devSenseiQuote(at), Kind: kind, Text: devSenseiQuote(text)})
}

// devSenseiQuote makes text of the file one short line without control or formatting characters.
func devSenseiQuote(s string) string {
	s = util.StripFormatting(util.StripControl(strings.Join(strings.Fields(s), " ")))
	if len(s) > maxDevSenseiQuote {
		s = strings.ToValidUTF8(s[:maxDevSenseiQuote], "") + "…"
	}
	return s
}

func devSenseiText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	out, _ := yaml.Marshal(v)
	return strings.TrimSpace(string(out))
}

func (c *devSenseiConverter) collectGroups(at string, workflow map[string]any) {
	attrs, ok := workflow["custom-attributes"].(map[string]any)
	if !ok {
		return
	}
	groups, _ := attrs["custom-groups"].(map[string]any)
	for _, name := range sortedKeys(groups) {
		members, ok := groups[name].([]any)
		if !ok {
			c.note(at+".custom-attributes.custom-groups."+name, DevSenseiNotMapped, "a group must be a list")
			continue
		}
		if old, ok := c.rawGroups[name]; ok {
			if !slices.EqualFunc(old, members, func(a, b any) bool { return devSenseiText(a) == devSenseiText(b) }) {
				c.note(at+".custom-attributes.custom-groups."+name, DevSenseiNotMapped, "another workflow defines this group differently; the first one is used")
			}
			continue
		}
		c.rawGroups[name] = members
	}
}

// resolveGroups turns the custom groups into lists of "@user": a group in a group is expanded, e-mail addresses are
// resolved, and what can't be named in a rules file (Bitbucket groups, unknown addresses) is left out.
func (c *devSenseiConverter) resolveGroups() {
	var expand func(name string, seen map[string]bool) []string
	expand = func(name string, seen map[string]bool) []string {
		var out []string
		for _, m := range c.rawGroups[name] {
			at := "custom-groups." + name
			id, _ := m.(string)
			if group, ok := strings.CutPrefix(id, "@@"); ok {
				if _, custom := c.rawGroups[group]; !custom {
					c.note(at, DevSenseiNotMapped, "%s is a Bitbucket or reviewer group, which a rules file can't name; list its members or use a team (@org/team)", id)
				} else if seen[group] {
					c.note(at, DevSenseiNotMapped, "%s includes itself", id)
				} else {
					seen[group] = true
					out = append(out, expand(group, seen)...)
					delete(seen, group)
				}
				continue
			}
			if user, ok := c.user(at, m); ok {
				out = append(out, user)
			}
		}
		return out
	}
	for _, name := range sortedKeys(c.rawGroups) {
		if !rulesGroupName.MatchString(name) {
			c.note("custom-groups."+name, DevSenseiNotMapped, "a group name in a rules file is 1 to 64 letters, digits, '_', '.' or '-'")
			continue
		}
		members := dedupeFold(expand(name, map[string]bool{name: true}))
		if len(members) == 0 {
			c.note("custom-groups."+name, DevSenseiNotMapped, "no member of the group can be named in a rules file")
			continue
		}
		c.groups[name] = members
	}
}

// user turns a DevSensei user reference (alice, @alice, alice@example.com) into "@alice".
func (c *devSenseiConverter) user(at string, v any) (string, bool) {
	id, ok := v.(string)
	if !ok {
		c.note(at, DevSenseiNotMapped, "%s is no user", devSenseiText(v))
		return "", false
	}
	if i := strings.IndexByte(id, '@'); i > 0 { // an e-mail address
		if c.resolveEmail != nil {
			if name, ok := c.resolveEmail(id); ok {
				return "@" + name, true
			}
		}
		c.note(at, DevSenseiNotMapped, "%s: no user has this e-mail address; put the user's name instead", id)
		return "", false
	}
	name := "@" + strings.TrimPrefix(id, "@")
	if !rulesUserName.MatchString(name) {
		c.note(at, DevSenseiNotMapped, "%s is no user name", id)
		return "", false
	}
	return name, true
}

// workflowScope is what a workflow's conditions say about the pull requests it applies to.
type workflowScope struct {
	targets []string // branch patterns of the destination, "*" when the conditions don't name one
	source  string   // a glob over the source branch, "" for any
	dropped []string // conditions the rules file can't express
}

func (c *devSenseiConverter) workflow(at string, w map[string]any) {
	for _, key := range sortedKeys(w) {
		switch key {
		case "name", "conditions", "actions", "merge-checks", "custom-attributes":
		case "retrigger-on", "overrides", "ignore-directory-scope":
			c.note(at+"."+key, DevSenseiNotMapped, "the rules file has no %s", key)
		default:
			c.note(at+"."+key, DevSenseiNotMapped, "unknown key")
		}
	}
	if attrs, ok := w["custom-attributes"].(map[string]any); ok {
		for _, key := range sortedKeys(attrs) {
			switch key {
			case "custom-groups":
			case "codeowners":
				lines := 0
				if co, ok := attrs[key].(map[string]any); ok {
					lines = len(strings.FieldsFunc(devSenseiText(co["rules"]), func(r rune) bool { return r == '\n' }))
				}
				c.note(at+".custom-attributes.codeowners", DevSenseiNotMapped,
					"%d code owner rules: a rules file has no code owners; put them in CODEOWNERS (\"!pattern\" exclusions and \"@@group\" owners need rewriting)", lines)
			default:
				c.note(at+".custom-attributes."+key, DevSenseiNotMapped, "unknown custom attribute (Jira and other attributes aren't mapped)")
			}
		}
	}
	scope := c.scope(at+".conditions", w["conditions"])

	if checks, ok := w["merge-checks"].([]any); ok && len(checks) > 0 {
		for _, cond := range scope.dropped {
			c.note(at+".conditions", DevSenseiApproximated, "%s: the rules file can't express this condition, so the merge checks apply whatever it says", cond)
		}
		if scope.source != "" {
			c.note(at+".conditions", DevSenseiApproximated, "source %s: the merge checks apply to pull requests from every branch", scope.source)
		}
		merged := RulesChecks{}
		for i, check := range checks {
			c.mergeCheck(fmt.Sprintf("%s.merge-checks[%d]", at, i), check, &merged)
		}
		for _, target := range scope.targets {
			c.addChecks(target, merged)
		}
	} else if w["merge-checks"] != nil && !ok {
		c.note(at+".merge-checks", DevSenseiNotMapped, "merge-checks must be a list")
	}

	actions, ok := w["actions"].([]any)
	if !ok && w["actions"] != nil {
		c.note(at+".actions", DevSenseiNotMapped, "actions must be a list")
	}
	for i, action := range actions {
		aat := fmt.Sprintf("%s.actions[%d]", at, i)
		m, ok := action.(map[string]any)
		if !ok {
			name := devSenseiText(action)
			if devSenseiNotMappedActions[name] {
				c.note(aat, DevSenseiNotMapped, "the rules file has no %s", name)
			} else {
				c.note(aat, DevSenseiNotMapped, "unknown action %s", name)
			}
			continue
		}
		for _, name := range sortedKeys(m) {
			switch {
			case name == "add-reviewers":
				c.addReviewers(aat+".add-reviewers", m[name], scope)
			case devSenseiNotMappedActions[name]:
				c.note(aat+"."+name, DevSenseiNotMapped, "the rules file has no %s", name)
			default:
				c.note(aat+"."+name, DevSenseiNotMapped, "unknown action")
			}
		}
	}
}

// scope reads the destination and source of a workflow's conditions, a list joined with "and".
func (c *devSenseiConverter) scope(at string, conditions any) workflowScope {
	s := workflowScope{}
	var targets, unmapped []string // unmapped: destination conditions no branch pattern stands for
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case nil:
		case []any:
			for _, e := range v {
				walk(e)
			}
		case map[string]any:
			for _, key := range sortedKeys(v) {
				switch key {
				case "and":
					walk(v[key])
				case "or": // an or of destinations is a list of patterns; any other or is left out
					list, _ := v[key].([]any)
					var patterns, bad []string
					for _, e := range list {
						pattern, dest, ok := devSenseiDestination(e)
						if !dest {
							patterns, bad = nil, nil
							break
						} else if ok {
							patterns = append(patterns, pattern)
						} else {
							bad = append(bad, devSenseiText(e))
						}
					}
					if len(patterns)+len(bad) == 0 {
						s.dropped = append(s.dropped, "or: "+devSenseiText(v[key]))
					} else {
						targets = append(targets, patterns...)
						unmapped = append(unmapped, bad...)
					}
				default:
					s.dropped = append(s.dropped, key+": "+devSenseiText(v[key]))
				}
			}
		default:
			cond := devSenseiText(v)
			if pattern, dest, ok := devSenseiDestination(cond); ok {
				targets = append(targets, pattern)
				return
			} else if dest {
				unmapped = append(unmapped, cond)
				return
			}
			if m := devSenseiCompare.FindStringSubmatch(cond); m != nil {
				value := m[3] + m[4] + m[5]
				switch {
				case m[1] == "source" && (m[2] == "=" || m[2] == "~=") && s.source == "":
					if pattern, ok := devSenseiPattern(m[2], value); ok && ValidateGlobPattern(pattern, '/') == nil {
						s.source = pattern
						return
					}
				case m[1] == "author":
					c.note(at, DevSenseiNotMapped, "%s: a condition on the author (for example to leave out bots) isn't mapped; check by hand who it was meant for", cond)
					return
				}
			}
			s.dropped = append(s.dropped, cond)
		}
	}
	walk(conditions)
	if len(targets) > 1 && devSenseiDestinations(conditions) > 1 {
		c.note(at, DevSenseiApproximated, "several destination conditions joined with and; each pattern gets the workflow's rules")
	}
	for _, t := range targets {
		if err := validateBranchPattern(t); err != nil {
			unmapped = append(unmapped, "destination "+t+": "+err.Error())
		} else if !slices.Contains(s.targets, t) {
			s.targets = append(s.targets, t)
		}
	}
	// a destination that can't be mapped must not lose the workflow's rules: they apply to every branch
	for _, cond := range unmapped {
		c.note(at, DevSenseiApproximated, "%s: no branch pattern stands for this destination, so the workflow applies to every branch", cond)
	}
	if len(s.targets) == 0 || len(unmapped) > 0 {
		s.targets = append(s.targets, "*")
	}
	return s
}

// devSenseiDestinations counts the destination conditions of conditions joined with and (an or counts once).
func devSenseiDestinations(v any) int {
	switch v := v.(type) {
	case []any:
		n := 0
		for _, e := range v {
			n += devSenseiDestinations(e)
		}
		return n
	case map[string]any:
		n := devSenseiDestinations(v["and"])
		if v["or"] != nil {
			n++
		}
		return n
	}
	if _, dest, _ := devSenseiDestination(v); dest {
		return 1
	}
	return 0
}

// devSenseiDestination reads `destination = 'main'` (an exact name) or `destination ~= 'release/*'` (a Bitbucket
// pattern). dest reports a destination condition of either kind, ok that a branch pattern stands for it.
func devSenseiDestination(v any) (pattern string, dest, ok bool) {
	cond, isString := v.(string)
	if !isString {
		return "", false, false
	}
	m := devSenseiCompare.FindStringSubmatch(cond)
	if m == nil || m[1] != "destination" || (m[2] != "=" && m[2] != "~=") {
		return "", false, false
	}
	pattern, ok = devSenseiPattern(m[2], m[3]+m[4]+m[5])
	return pattern, true, ok
}

// devSenseiPattern translates the value of a branch condition: with "=" an exact name, with "~=" a Bitbucket
// pattern, which matches a suffix of the ref and ends in "**" after a trailing "/".
func devSenseiPattern(op, value string) (string, bool) {
	if value == "" {
		return "", false
	}
	if op == "=" {
		return BitbucketBranchName(value), true
	}
	rule, _, ok := BitbucketPatternRule(value)
	return rule, ok
}

func (c *devSenseiConverter) addChecks(target string, checks RulesChecks) {
	cur, ok := c.branches[target]
	if !ok {
		cur = &RulesChecks{}
		c.branches[target] = cur
		c.order = append(c.order, target)
	}
	cur.MinApprovals = max(cur.MinApprovals, checks.MinApprovals)
	cur.CodeOwnerApprovals = max(cur.CodeOwnerApprovals, checks.CodeOwnerApprovals)
	cur.TasksResolved = cur.TasksResolved || checks.TasksResolved
	if checks.BuildsGreen != nil {
		cur.BuildsGreen = checks.BuildsGreen
	}
}

// number reads a count of at least 1. A count above what a rules file asks becomes that maximum: stricter checks
// would be lost otherwise.
func (c *devSenseiConverter) number(at string, v any) (int64, bool) {
	n, ok := v.(int)
	if !ok || n < 1 {
		c.note(at, DevSenseiNotMapped, "%s: must be a positive number", devSenseiText(v))
		return 0, false
	}
	return c.approvals(at, int64(n)), true
}

// approvals caps a number of approvals at the most a rules file asks.
func (c *devSenseiConverter) approvals(at string, n int64) int64 {
	if n > maxRulesApprovals {
		c.note(at, DevSenseiApproximated, "%d approvals became %d, the most a rules file asks", n, maxRulesApprovals)
		return maxRulesApprovals
	}
	return n
}

var devSenseiBuilds = &RulesBuilds{Enabled: true}

// mergeCheck maps one entry of merge-checks: a string alias, or a mapping whose keys are each mapped or noted.
func (c *devSenseiConverter) mergeCheck(at string, check any, into *RulesChecks) {
	if s, ok := check.(string); ok {
		if s == "no-open-tasks" {
			into.TasksResolved = true
		} else {
			c.note(at, DevSenseiNotMapped, "unknown merge check %s", s)
		}
		return
	}
	m, ok := check.(map[string]any)
	if !ok {
		c.note(at, DevSenseiNotMapped, "unknown merge check %s", devSenseiText(check))
		return
	}
	for _, key := range sortedKeys(m) {
		kat := at + "." + key
		switch key {
		case "minimum-approvals":
			if n, ok := c.number(kat, m[key]); ok {
				into.MinApprovals = max(into.MinApprovals, n)
			}
		case "minimum-successful-builds":
			if n, ok := c.number(kat, m[key]); ok {
				into.BuildsGreen = devSenseiBuilds
				if n > 1 {
					c.note(kat, DevSenseiApproximated, "%d became buildsGreen: true (every build of the head commit succeeded, and there is one); it doesn't count builds", n)
				}
			}
		case "codeowners-check":
			c.codeOwnersCheck(kat, m[key], into)
		case "fallback-owners":
			c.note(kat, DevSenseiNotMapped, "the rules file has no fallback owners")
		case "team-approval":
			c.note(kat, DevSenseiNotMapped, "the rules file has no team approval")
		case "check":
			list, ok := m[key].([]any)
			if s, isString := m[key].(string); isString {
				list, ok = []any{s}, true
			}
			if !ok {
				c.note(kat, DevSenseiNotMapped, "%s: a custom check must be a list of conditions", devSenseiText(m[key]))
				continue
			}
			title := devSenseiText(m["title"])
			for _, cond := range list {
				c.customCheck(at+" ("+title+")", devSenseiText(cond), into)
			}
		case "title":
			if m["check"] == nil {
				c.note(kat, DevSenseiNotMapped, "%s: a custom check without a check list", devSenseiText(m[key]))
			}
		default:
			c.note(kat, DevSenseiNotMapped, "unknown merge check")
		}
	}
}

func (c *devSenseiConverter) codeOwnersCheck(at string, v any, into *RulesChecks) {
	for line := range strings.SplitSeq(devSenseiText(v), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if g := devSenseiOwnerCheck.FindStringSubmatch(line); g != nil {
			if n, _ := strconv.ParseInt(g[2], 10, 64); n >= 1 {
				n = c.approvals(at, n)
				into.CodeOwnerApprovals = max(into.CodeOwnerApprovals, n)
				c.note(at, DevSenseiWeaker,
					"%s became codeOwnerApprovals: %d: that many approvals, and a code owner of CODEOWNERS for every changed file, not %d of @@%s on the group's paths", line, n, n, g[1])
				continue
			}
		}
		c.note(at, DevSenseiNotMapped, "%s: only Check(@@group >= n) lines map", line)
	}
}

// customCheck maps one condition of a custom merge check, where it means one of the rules file's checks.
func (c *devSenseiConverter) customCheck(at, cond string, into *RulesChecks) {
	if m := devSenseiNotCall.FindStringSubmatch(cond); m != nil {
		c.note(at, DevSenseiBuiltIn, "%s: gitdepo never merges a draft or a pull request with conflicts", cond)
		return
	}
	if m := devSenseiCount.FindStringSubmatch(cond); m != nil {
		n, _ := strconv.ParseInt(m[3], 10, 64)
		switch {
		case m[1] == "approved-by" && m[2] == "=" && n >= 1:
			into.MinApprovals = max(into.MinApprovals, c.approvals(at, n))
			c.note(at, DevSenseiApproximated, "%s became minApprovals: %d: more approvals don't block the merge", cond, min(n, maxRulesApprovals))
			return
		case m[1] == "approved-by" && m[2] != "=":
			if m[2] == ">" {
				n++
			}
			if n >= 1 {
				into.MinApprovals = max(into.MinApprovals, c.approvals(at, n))
				return
			}
		case m[1] == "open-tasks" && m[2] == "=" && n == 0:
			into.TasksResolved = true
			return
		case (m[1] == "builds.failed" || m[1] == "builds.in-progress") && m[2] == "=" && n == 0,
			m[1] == "builds.successful" && m[2] != "=" && n <= 1:
			into.BuildsGreen = devSenseiBuilds
			return
		case m[1] == "builds.successful" && m[2] != "=":
			into.BuildsGreen = devSenseiBuilds
			c.note(at, DevSenseiApproximated, "%s became buildsGreen: true (every build succeeded, and there is one); it doesn't count builds", cond)
			return
		}
	}
	c.note(at, DevSenseiNotMapped, "%s: the rules file has no custom checks", cond)
}

func (c *devSenseiConverter) addReviewers(at string, v any, scope workflowScope) {
	m, ok := v.(map[string]any)
	if !ok {
		c.note(at, DevSenseiNotMapped, "add-reviewers must be a mapping")
		return
	}
	var reviewers []string
	var pick *RulesPick
	for _, key := range sortedKeys(m) {
		switch key {
		case "members":
			list, ok := m[key].([]any)
			if !ok {
				c.note(at+".members", DevSenseiNotMapped,
					"%s: only a list of members maps; gitdepo asks the code owners of CODEOWNERS for a review by itself", devSenseiText(m[key]))
				continue
			}
			for _, member := range list {
				id, _ := member.(string)
				if group, ok := strings.CutPrefix(id, "@@"); ok {
					if _, custom := c.groups[group]; custom {
						reviewers = append(reviewers, id)
					} else if _, raw := c.rawGroups[group]; !raw {
						c.note(at+".members", DevSenseiNotMapped, "%s is a Bitbucket or reviewer group, which a rules file can't name", id)
					} // a custom group that ended up empty has its note already
					continue
				}
				if user, ok := c.user(at+".members", member); ok {
					reviewers = append(reviewers, user)
				}
			}
		case "assignment-routing":
			routing, _ := m[key].(map[string]any)
			for _, r := range sortedKeys(routing) {
				if n, ok := routing[r].(int); ok && r == "random" && n >= 1 && n <= maxRulesNames {
					pick = &RulesPick{Random: n}
				} else {
					c.note(at+".assignment-routing."+r, DevSenseiNotMapped, "only random routing maps; everyone listed is asked")
				}
			}
			if routing == nil {
				c.note(at+".assignment-routing", DevSenseiNotMapped, "assignment-routing must be a mapping")
			}
		case "assignment-limit", "strategy":
			c.note(at+"."+key, DevSenseiNotMapped, "the rules file has no %s (its review requests never block a merge)", key)
		default:
			c.note(at+"."+key, DevSenseiNotMapped, "unknown key")
		}
	}
	reviewers = dedupeFold(reviewers)
	if len(reviewers) == 0 {
		c.note(at, DevSenseiNotMapped, "no reviewer can be named in a rules file")
		return
	}
	for _, cond := range scope.dropped {
		c.note(at, DevSenseiApproximated, "%s: the rules file can't express this condition, so the reviewers are asked whatever it says", cond)
	}
	for _, target := range scope.targets {
		c.reviewers = append(c.reviewers, devSenseiReviewers{Target: target, Source: scope.source, Reviewers: reviewers, Pick: pick})
	}
}

func dedupeFold(names []string) []string {
	out := make([]string, 0, len(names))
	seen := map[string]bool{}
	for _, n := range names {
		if !seen[strings.ToLower(n)] {
			seen[strings.ToLower(n)] = true
			out = append(out, n)
		}
	}
	return out
}
