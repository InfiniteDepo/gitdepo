// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

// Package codequery parses the code search query language: terms (plain words, "quoted literals" and /regular
// expressions/), AND, OR, NOT and parentheses, and the filters repo:, -repo:, file: (path:), -file:, lang:, case:,
// branch: (rev:) and type:. It is the one parser of every search path; the engines map the parsed Query.
package codequery

import (
	"errors"
	"fmt"
	"regexp/syntax"
	"slices"
	"strings"

	"github.com/go-enry/go-enry/v2"
)

// Kind is the kind of a Node.
type Kind int

const (
	Term Kind = iota
	And
	Or
	Not
)

// Node is a part of the content query: a term, or the AND, OR or NOT of its Sub nodes.
type Node struct {
	Kind  Kind    `json:"k"`
	Value string  `json:"v,omitempty"` // Term: the literal, or the regular expression with Regex
	Regex bool    `json:"r,omitempty"`
	Sub   []*Node `json:"s,omitempty"`
}

// Case is the case sensitivity of a search.
type Case int

const (
	// CaseAuto (the default): a literal with an uppercase letter matches case-sensitively, everything else doesn't.
	CaseAuto Case = iota
	CaseYes
	CaseNo
)

// Query is a parsed query. The repo: filters are resolved by the caller against the repositories it may search; the
// engine never sees them.
type Query struct {
	Content  *Node
	Repos    []string `json:",omitempty"` // regular expressions on owner/[project/]name, any of them
	NotRepos []string `json:",omitempty"` // none of them
	Files    []string `json:",omitempty"` // regular expressions on the path, all of them
	NotFiles []string `json:",omitempty"` // none of them
	Langs    []string `json:",omitempty"` // any of them
	Case     Case     `json:",omitempty"`
	Branch   string   `json:",omitempty"`
	PathOnly bool     `json:",omitempty"` // type:file: the terms match the path, not the content
}

// Bare is how a run of plain words is read, after the search mode.
type Bare int

const (
	// Phrase reads a run of words as one literal, spaces included (exact mode).
	Phrase Bare = iota
	// Words reads each word as a term, any of which may match (union and fuzzy modes).
	Words
	// Regex reads a run of words as one regular expression (regex mode). Quotes, slashes, parentheses and operators
	// are part of it; only filters are read.
	Regex
)

const (
	// MaxTerms caps the terms and filters of a query.
	MaxTerms = 16
	// MaxDepth caps the nesting of parentheses and NOT.
	MaxDepth = 4
)

// ErrInvalid is wrapped by every parse error.
var ErrInvalid = errors.New("invalid query")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalid}, args...)...)
}

// filterNames maps every filter name to the filter it is.
var filterNames = map[string]string{
	"repo": "repo", "file": "file", "path": "file", "lang": "lang", "language": "lang",
	"case": "case", "branch": "branch", "rev": "branch", "type": "type",
}

type tokKind int

const (
	tWord tokKind = iota
	tQuoted
	tRegex
	tFilter
	tLParen
	tRParen
	tAnd
	tOr
	tNot
)

type token struct {
	kind       tokKind
	text       string // the word, the literal, the expression or the filter value
	start, end int    // in the query, for words
	name       string // filter
	neg        bool   // -filter
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

// hasOperator tells if the query uses AND, OR or NOT: only then are parentheses groups, so that code such as
// `if (x)` is searched as written.
func hasOperator(s string) bool {
	return slices.ContainsFunc(strings.Fields(s), func(f string) bool { return f == "AND" || f == "OR" || f == "NOT" })
}

// readQuoted reads the "literal" at s[i] (backslash escapes \" and \\), returning it and the index after it.
func readQuoted(s string, i int) (string, int, error) {
	var b strings.Builder
	for j := i + 1; j < len(s); j++ {
		switch c := s[j]; {
		case c == '\\' && j+1 < len(s) && (s[j+1] == '"' || s[j+1] == '\\'):
			b.WriteByte(s[j+1])
			j++
		case c == '"':
			return b.String(), j + 1, nil
		default:
			b.WriteByte(c)
		}
	}
	return "", 0, invalid("a quote is not closed")
}

// readRegex reads the /expression/ at s[i]: it ends at its first slash, which must come before a space, the end or (in
// a query with groups) a closing parenthesis, it doesn't start or end with a space, and \/ is a slash. ok is false
// when there is none: the text is words, such as /usr/bin/ or a / b / c.
func readRegex(s string, i int, groups bool) (string, int, bool) {
	var b strings.Builder
	for j := i + 1; j < len(s); j++ {
		switch c := s[j]; {
		case c == '\\' && j+1 < len(s):
			if s[j+1] != '/' {
				b.WriteByte(c)
			}
			b.WriteByte(s[j+1])
			j++
		case c == '/':
			// the first slash ends it, before a space, the end or (in a query with groups) a closing parenthesis:
			// `/usr/bin/ x` and `x / y / z` are text
			v := b.String()
			if v == "" || isSpace(v[0]) || isSpace(v[len(v)-1]) || j+1 < len(s) && !isSpace(s[j+1]) && !(groups && s[j+1] == ')') {
				return "", 0, false
			}
			return v, j + 1, true
		default:
			b.WriteByte(c)
		}
	}
	return "", 0, false
}

// filterPrefix is the filter named at the start of s and the length of "[-]name:"; n is 0 for none.
func filterPrefix(s string) (name string, neg bool, n int) {
	if strings.HasPrefix(s, "-") {
		neg, n = true, 1
	}
	before, _, ok := strings.Cut(s[n:], ":")
	if !ok || strings.ContainsFunc(before, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' || r == '\r' }) {
		return "", false, 0
	}
	name, ok = filterNames[strings.ToLower(before)]
	if !ok {
		return "", false, 0
	}
	return name, neg, n + len(before) + 1
}

func lex(s string, bare Bare) ([]token, error) {
	groups := bare != Regex && hasOperator(s)
	var toks []token
	depth := 0
	closeGroups := func(i int) int { // the closing parentheses right after a quote, a regex or a filter
		for groups && i < len(s) && s[i] == ')' && depth > 0 {
			toks = append(toks, token{kind: tRParen})
			depth--
			i++
		}
		return i
	}
	for i := 0; i < len(s); {
		if isSpace(s[i]) {
			i++
			continue
		}
		if bare != Regex {
			switch {
			case s[i] == '"':
				n, d := len(toks), depth
				v, j, err := readQuoted(s, i)
				if err == nil {
					toks = append(toks, token{kind: tQuoted, text: v})
					if j = closeGroups(j); j >= len(s) || isSpace(s[j]) {
						i = j
						continue
					}
					toks, depth = toks[:n], d
					err = invalid("a quoted literal must be followed by a space")
				}
				if bare != Phrase {
					return nil, err
				}
				// in exact mode, code such as `"use strict";` or `"name":` is a word
			case groups && s[i] == '(':
				toks = append(toks, token{kind: tLParen})
				depth++
				i++
				continue
			case s[i] == '/':
				if v, j, ok := readRegex(s, i, groups); ok {
					if _, err := syntax.Parse(v, syntax.Perl); err == nil || bare != Phrase {
						toks = append(toks, token{kind: tRegex, text: v})
						i = closeGroups(j)
						continue
					}
					// in exact mode, code such as `/* comment */` is words
				}
			}
		}
		if name, neg, n := filterPrefix(s[i:]); n > 0 && i+n < len(s) && !isSpace(s[i+n]) {
			j := i + n
			var v string
			if s[j] == '"' {
				var err error
				if v, j, err = readQuoted(s, j); err != nil {
					return nil, err
				}
			} else {
				k := j
				for k < len(s) && !isSpace(s[k]) {
					k++
				}
				for end := k; groups && k > j && s[k-1] == ')' && end-k < depth && strings.Count(s[j:k], ")") > strings.Count(s[j:k], "("); {
					k-- // closes a group, unless the value's own parentheses need it
				}
				v, j = s[j:k], k
			}
			toks = append(toks, token{kind: tFilter, name: name, neg: neg, text: v})
			if i = closeGroups(j); i < len(s) && !isSpace(s[i]) {
				return nil, invalid("a filter must be followed by a space")
			}
			continue
		}
		j := i
		for j < len(s) && !isSpace(s[j]) {
			j++
		}
		end := j
		for groups && end > i && s[end-1] == ')' && j-end < depth && strings.Count(s[i:end], ")") > strings.Count(s[i:end], "(") {
			end-- // closes a group, unless the word's own parentheses need it
		}
		switch w := s[i:end]; {
		case w == "":
		case groups && w == "AND":
			toks = append(toks, token{kind: tAnd})
		case groups && w == "OR":
			toks = append(toks, token{kind: tOr})
		case groups && w == "NOT":
			toks = append(toks, token{kind: tNot})
		default:
			toks = append(toks, token{kind: tWord, text: w, start: i, end: end})
		}
		closeGroups(end)
		i = j
	}
	if depth > 0 {
		return nil, invalid("a parenthesis is not closed")
	}
	return toks, nil
}

// pnode is a parse tree node: a content node, or a filter.
type pnode struct {
	node   *Node
	filter *token
	sub    []*pnode
	kind   Kind
	group  bool // in parentheses
}

type parser struct {
	s     string
	bare  Bare
	toks  []token
	pos   int
	terms int
}

func (p *parser) peek() *token {
	if p.pos < len(p.toks) {
		return &p.toks[p.pos]
	}
	return nil
}

func (p *parser) count() error {
	if p.terms++; p.terms > MaxTerms {
		return invalid("more than %d terms and filters", MaxTerms)
	}
	return nil
}

func (p *parser) term(v string, regex bool) (*pnode, error) {
	if err := p.count(); err != nil {
		return nil, err
	}
	if v == "" {
		return nil, invalid("an empty term")
	}
	if regex {
		if _, err := syntax.Parse(v, syntax.Perl); err != nil {
			return nil, invalid("%q is not a valid regular expression: %w", v, err)
		}
	}
	return &pnode{kind: Term, node: &Node{Kind: Term, Value: v, Regex: regex}}, nil
}

// join builds an AND or OR, flattening nested ones of the same kind.
func join(kind Kind, parts []*pnode) *pnode {
	if len(parts) == 1 {
		return parts[0]
	}
	n := &pnode{kind: kind}
	for _, part := range parts {
		if part.kind == kind && part.node == nil && part.filter == nil && !part.group {
			n.sub = append(n.sub, part.sub...)
		} else {
			n.sub = append(n.sub, part)
		}
	}
	return n
}

func (p *parser) or(depth int) (*pnode, error) {
	var parts []*pnode
	for {
		n, err := p.and(depth)
		if err != nil {
			return nil, err
		}
		parts = append(parts, n)
		if t := p.peek(); t == nil || t.kind != tOr {
			return join(Or, parts), nil
		}
		p.pos++
	}
}

func (p *parser) and(depth int) (*pnode, error) {
	var parts []*pnode
	for {
		t := p.peek()
		if t == nil || t.kind == tOr || t.kind == tRParen {
			if len(parts) == 0 {
				return nil, invalid("AND, OR and parentheses need a term on each side")
			}
			return join(And, parts), nil
		}
		if t.kind == tAnd {
			if len(parts) == 0 {
				return nil, invalid("AND needs a term on each side")
			}
			p.pos++
			if t := p.peek(); t == nil || t.kind == tOr || t.kind == tRParen || t.kind == tAnd {
				return nil, invalid("AND needs a term on each side")
			}
			continue
		}
		n, err := p.unary(depth)
		if err != nil {
			return nil, err
		}
		parts = append(parts, n)
	}
}

func (p *parser) unary(depth int) (*pnode, error) {
	t := p.peek()
	switch t.kind {
	case tNot:
		if depth >= MaxDepth {
			return nil, invalid("nested more than %d levels", MaxDepth)
		}
		p.pos++
		if t := p.peek(); t == nil || t.kind == tOr || t.kind == tRParen || t.kind == tAnd {
			return nil, invalid("NOT needs a term after it")
		}
		n, err := p.unary(depth + 1)
		if err != nil {
			return nil, err
		}
		return &pnode{kind: Not, sub: []*pnode{n}}, nil
	case tLParen:
		if depth >= MaxDepth {
			return nil, invalid("nested more than %d levels", MaxDepth)
		}
		p.pos++
		n, err := p.or(depth + 1)
		if err != nil {
			return nil, err
		}
		if t := p.peek(); t == nil || t.kind != tRParen {
			return nil, invalid("a parenthesis is not closed")
		}
		p.pos++
		n.group = n.node == nil && n.filter == nil
		return n, nil
	case tRParen:
		return nil, invalid("a parenthesis closes no group")
	case tQuoted:
		p.pos++
		return p.term(t.text, false)
	case tRegex:
		p.pos++
		return p.term(t.text, true)
	case tFilter:
		p.pos++
		if err := p.count(); err != nil {
			return nil, err
		}
		return &pnode{filter: t}, nil
	}
	// a run of words
	first := p.pos
	for p.pos < len(p.toks) && p.toks[p.pos].kind == tWord {
		p.pos++
	}
	run := p.toks[first:p.pos]
	if p.bare != Words {
		return p.term(p.s[run[0].start:run[len(run)-1].end], p.bare == Regex)
	}
	parts := make([]*pnode, 0, len(run))
	for _, w := range run {
		n, err := p.term(w.text, false)
		if err != nil {
			return nil, err
		}
		parts = append(parts, n)
	}
	return join(Or, parts), nil
}

// Parse parses a query; bare says how runs of plain words are read. Every error wraps ErrInvalid.
func Parse(s string, bare Bare) (*Query, error) {
	toks, err := lex(s, bare)
	if err != nil {
		return nil, err
	}
	if len(toks) == 0 {
		return nil, invalid("the query is empty")
	}
	p := &parser{s: s, bare: bare, toks: toks}
	root, err := p.or(0)
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.toks) {
		return nil, invalid("a parenthesis closes no group")
	}

	q := &Query{}
	var content []*pnode
	top := []*pnode{root}
	if composite(root, And) {
		top = root.sub
	} else if composite(root, Or) {
		// a filter beside an OR applies to the whole query (`a OR b lang:go`), as on GitHub; one kind in two parts
		// (`a lang:go OR b lang:rust`) would read as "a or b, in Go or Rust", so it is refused
		top = nil
		kinds := map[string]int{} // the part of the OR each kind of filter is in
		for i, part := range root.sub {
			if part.filter != nil {
				return nil, invalid("AND, OR and parentheses need a term on each side")
			}
			if !composite(part, And) {
				continue
			}
			var rest []*pnode
			for _, n := range part.sub {
				if f := n.filter; f != nil {
					kind := f.name + ":"
					if f.neg {
						kind = "-" + kind
					}
					if j, ok := kinds[kind]; ok && j != i {
						return nil, invalid("%s filters apply to the whole query: give them in one place, not on both sides of an OR", kind)
					}
					kinds[kind] = i
					top = append(top, n)
				} else {
					rest = append(rest, n)
				}
			}
			if len(rest) == 0 {
				return nil, invalid("AND, OR and parentheses need a term on each side")
			}
			root.sub[i] = join(And, rest)
		}
		top = append(top, root)
	}
	for _, n := range top {
		if n.filter != nil {
			if err := q.apply(n.filter); err != nil {
				return nil, err
			}
			continue
		}
		c, err := contentNode(n)
		if err != nil {
			return nil, err
		}
		content = append(content, c)
	}
	if bare == Regex && len(content) > 1 {
		// the text around filters is one regular expression (regex mode reads no operators)
		parts := make([]string, 0, len(content))
		for _, c := range content {
			parts = append(parts, c.node.Value)
		}
		v := strings.Join(parts, " ")
		if _, err := syntax.Parse(v, syntax.Perl); err != nil {
			return nil, invalid("%q is not a valid regular expression: %w", v, err)
		}
		content = []*pnode{{kind: Term, node: &Node{Kind: Term, Value: v, Regex: true}}}
	}
	switch len(content) {
	case 0:
		return nil, invalid("the query needs a term to search for, not only filters")
	case 1:
		q.Content = content[0].node
	default:
		q.Content = &Node{Kind: And}
		for _, c := range content {
			q.Content.Sub = append(q.Content.Sub, c.node)
		}
	}
	if !positive(q.Content) {
		return nil, invalid("the query needs a term that is not negated")
	}
	return q, nil
}

// composite tells if n is an AND or OR of kind outside parentheses.
func composite(n *pnode, kind Kind) bool {
	return n.kind == kind && n.node == nil && n.filter == nil && !n.group
}

// contentNode turns a parse node into a content node; a filter below the top level is refused.
func contentNode(n *pnode) (*pnode, error) {
	switch {
	case n.filter != nil:
		return nil, invalid("filters such as %s: can't be inside parentheses, OR or NOT", n.filter.name)
	case n.node != nil:
		return n, nil
	}
	out := &Node{Kind: n.kind}
	for _, s := range n.sub {
		c, err := contentNode(s)
		if err != nil {
			return nil, err
		}
		out.Sub = append(out.Sub, c.node)
	}
	return &pnode{node: out}, nil
}

// positive tells if every match of n holds a term: an AND with one such part, an OR whose parts all are.
func positive(n *Node) bool {
	switch n.Kind {
	case Term:
		return true
	case And:
		return slices.ContainsFunc(n.Sub, positive)
	case Or:
		return !slices.ContainsFunc(n.Sub, func(s *Node) bool { return !positive(s) })
	}
	return false
}

func (q *Query) apply(t *token) error {
	if t.text == "" {
		return invalid("%s: needs a value", t.name)
	}
	if t.neg && t.name != "repo" && t.name != "file" {
		return invalid("-%s: is not a filter, only -repo: and -file: are", t.name)
	}
	switch t.name {
	case "repo", "file":
		if _, err := syntax.Parse(t.text, syntax.Perl); err != nil {
			return invalid("%s:%s is not a valid regular expression: %w", t.name, t.text, err)
		}
		switch {
		case t.name == "repo" && t.neg:
			q.NotRepos = append(q.NotRepos, t.text)
		case t.name == "repo":
			q.Repos = append(q.Repos, t.text)
		case t.neg:
			q.NotFiles = append(q.NotFiles, t.text)
		default:
			q.Files = append(q.Files, t.text)
		}
	case "lang":
		q.Langs = append(q.Langs, Language(t.text))
	case "case":
		c, ok := map[string]Case{"yes": CaseYes, "no": CaseNo, "auto": CaseAuto}[strings.ToLower(t.text)]
		if !ok {
			return invalid("case: takes yes, no or auto")
		}
		if q.Case != CaseAuto && q.Case != c {
			return invalid("case: is given twice")
		}
		q.Case = c
	case "branch":
		if q.Branch != "" && q.Branch != t.text {
			return invalid("branch: is given twice")
		}
		q.Branch = t.text
	case "type":
		switch strings.ToLower(t.text) {
		case "file", "path":
			q.PathOnly = true
		case "symbol":
			return invalid("type:symbol is not supported yet")
		default:
			return invalid(`type:%s is not a type (type:file is); quote it ("type:%s") to search for the text`, t.text, t.text)
		}
	}
	return nil
}

// Language is the name the indexers give the language named (any case, or an alias such as "golang"); "Plain Text"
// is files without a language.
func Language(name string) string {
	if strings.EqualFold(name, "Plain Text") {
		return "Plain Text"
	}
	if lang, ok := enry.GetLanguageByAlias(name); ok {
		return lang
	}
	return name
}

// Terms calls f for every term of the content.
func (q *Query) Terms(f func(*Node)) {
	var walk func(*Node)
	walk = func(n *Node) {
		if n.Kind == Term {
			f(n)
		}
		for _, s := range n.Sub {
			walk(s)
		}
	}
	walk(q.Content)
}

// HasRegex tells if a term is a regular expression.
func (q *Query) HasRegex() bool {
	has := false
	q.Terms(func(n *Node) { has = has || n.Regex })
	return has
}
