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
	if _, problems := ParseRulesFile(body.Bytes()); len(problems) > 0 {
		return nil, c.notes, fmt.Errorf("the converted rules file is invalid: %s", strings.Join(problems, "; "))
	}
	var buf bytes.Buffer
	buf.WriteString("# Converted from " + DevSenseiPath + ". Check it, and the notes below, before you rely on it.\n")
	for _, n := range c.notes {
		buf.WriteString("# - " + n.String() + "\n")
	}
	buf.Write(body.Bytes())
	return buf.Bytes(), c.notes, nil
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
	var targets []string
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
					var patterns []string
					for _, e := range list {
						pattern, ok := devSenseiDestination(e)
						if !ok {
							patterns = nil
							break
						}
						patterns = append(patterns, pattern)
					}
					if len(patterns) == 0 {
						s.dropped = append(s.dropped, "or: "+devSenseiText(v[key]))
					} else {
						targets = append(targets, patterns...)
					}
				default:
					s.dropped = append(s.dropped, key+": "+devSenseiText(v[key]))
				}
			}
		default:
			cond := devSenseiText(v)
			if pattern, ok := devSenseiDestination(cond); ok {
				targets = append(targets, pattern)
				return
			}
			if m := devSenseiCompare.FindStringSubmatch(cond); m != nil {
				value := m[3] + m[4] + m[5]
				switch {
				case m[1] == "source" && (m[2] == "=" || m[2] == "~=") && s.source == "":
					if m[2] == "=" {
						value = devSenseiExact(value)
					}
					if value != "" && ValidateGlobPattern(value, '/') == nil {
						s.source = value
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
	if len(targets) > 1 && !devSenseiOnlyOr(conditions) {
		c.note(at, DevSenseiApproximated, "several destination conditions joined with and; each pattern gets the workflow's rules")
	}
	for _, t := range targets {
		if err := validateBranchPattern(t); err != nil {
			c.note(at, DevSenseiNotMapped, "destination %s: %v", t, err)
			continue
		}
		if !slices.Contains(s.targets, t) {
			s.targets = append(s.targets, t)
		}
	}
	if len(targets) == 0 {
		s.targets = []string{"*"}
	} else if len(s.targets) == 0 {
		c.note(at, DevSenseiApproximated, "no destination could be mapped; the workflow applies to every branch")
		s.targets = []string{"*"}
	}
	return s
}

// devSenseiOnlyOr reports whether the destinations of conditions all sit in one or block.
func devSenseiOnlyOr(conditions any) bool {
	n := 0
	list, _ := conditions.([]any)
	for _, e := range list {
		if _, ok := devSenseiDestination(e); ok {
			n++
		} else if m, ok := e.(map[string]any); ok && m["or"] != nil {
			n++
		}
	}
	return n <= 1
}

// devSenseiDestination reads `destination = 'main'` (an exact name) or `destination ~= 'release/*'` (a glob).
func devSenseiDestination(v any) (string, bool) {
	cond, ok := v.(string)
	if !ok {
		return "", false
	}
	m := devSenseiCompare.FindStringSubmatch(cond)
	if m == nil || m[1] != "destination" || (m[2] != "=" && m[2] != "~=") {
		return "", false
	}
	value := m[3] + m[4] + m[5]
	if m[2] == "=" {
		value = devSenseiExact(value)
	}
	return value, value != ""
}

// devSenseiExact makes an exact branch name a pattern that matches only it.
func devSenseiExact(name string) string {
	if strings.ContainsAny(name, `*?[]{}\!`) {
		return "regex:" + regexp.QuoteMeta(name)
	}
	return name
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

func devSenseiNumber(at string, v any, c *devSenseiConverter) (int64, bool) {
	n, ok := v.(int)
	if !ok || n < 1 || n > maxRulesApprovals {
		c.note(at, DevSenseiNotMapped, "%s: must be a number from 1 to %d", devSenseiText(v), maxRulesApprovals)
		return 0, false
	}
	return int64(n), true
}

var devSenseiBuilds = &RulesBuilds{Enabled: true}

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
	switch {
	case m["minimum-approvals"] != nil:
		if n, ok := devSenseiNumber(at+".minimum-approvals", m["minimum-approvals"], c); ok {
			into.MinApprovals = max(into.MinApprovals, n)
		}
	case m["minimum-successful-builds"] != nil:
		if n, ok := devSenseiNumber(at+".minimum-successful-builds", m["minimum-successful-builds"], c); ok {
			into.BuildsGreen = devSenseiBuilds
			if n > 1 {
				c.note(at, DevSenseiApproximated, "minimum-successful-builds: %d became buildsGreen: true (every build of the head commit succeeded, and there is one); it doesn't count builds", n)
			}
		}
	case m["codeowners-check"] != nil:
		for line := range strings.SplitSeq(devSenseiText(m["codeowners-check"]), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if g := devSenseiOwnerCheck.FindStringSubmatch(line); g != nil {
				n, _ := strconv.ParseInt(g[2], 10, 64)
				if n >= 1 && n <= maxRulesApprovals {
					into.CodeOwnerApprovals = max(into.CodeOwnerApprovals, n)
					c.note(at+".codeowners-check", DevSenseiApproximated,
						"%s became codeOwnerApprovals: %d: that many approvals, and a code owner of CODEOWNERS for every changed file, not %d of @@%s on the group's paths", line, n, n, g[1])
					continue
				}
			}
			c.note(at+".codeowners-check", DevSenseiNotMapped, "%s: only Check(@@group >= n) lines map", line)
		}
		if m["fallback-owners"] != nil {
			c.note(at+".fallback-owners", DevSenseiNotMapped, "the rules file has no fallback owners")
		}
	case m["team-approval"] != nil:
		c.note(at+".team-approval", DevSenseiNotMapped, "the rules file has no team approval")
	case m["check"] != nil || m["title"] != nil:
		list, ok := m["check"].([]any)
		if !ok && m["check"] != nil {
			list = []any{m["check"]}
		}
		title := devSenseiText(m["title"])
		for _, cond := range list {
			c.customCheck(at+" ("+title+")", devSenseiText(cond), into)
		}
	default:
		c.note(at, DevSenseiNotMapped, "unknown merge check %s", devSenseiText(check))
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
		case m[1] == "approved-by" && m[2] != "=":
			if m[2] == ">" {
				n++
			}
			if n >= 1 && n <= maxRulesApprovals {
				into.MinApprovals = max(into.MinApprovals, n)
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
