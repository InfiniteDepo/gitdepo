// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package symbols

import (
	"bytes"
	"regexp"
)

// lineRule finds one kind of definition in a line. The last group of re is the name; with kind empty the first
// group is a word that kinds maps to the kind.
type lineRule struct {
	re      *regexp.Regexp
	kind    string
	kinds   map[string]string
	scope   bool // the definition encloses the more indented lines after it
	top     bool // only at indentation 0
	inClass bool // only directly inside a class-like scope
}

type lineLang struct {
	rules      []lineRule
	hashLine   bool // '#' starts a comment line (else "//", '*', and /* */ blocks)
	tripleStr  bool // """ and ''' strings span lines
	skipFirsts map[string]bool
}

type scope struct {
	indent     int
	name, kind string
}

// notNames are keywords a rule may take for a name, in every language.
var notNames = map[string]bool{
	"if": true, "for": true, "while": true, "switch": true, "catch": true, "return": true, "function": true,
	"new": true, "else": true, "do": true, "try": true, "throw": true, "synchronized": true, "super": true, "this": true,
}

var classKinds = map[string]bool{"class": true, "interface": true, "enum": true, "record": true, "annotation": true}

func extractLines(content []byte, l *lineLang) []Symbol {
	var (
		syms    []Symbol
		stack   []scope
		inBlock bool
		triple  string // the delimiter of the open """ or ''' string
	)
	for offset := 0; offset < len(content); {
		line := content[offset:]
		if nl := bytes.IndexByte(line, '\n'); nl >= 0 {
			line = line[:nl]
		}
		start := offset
		offset += len(line) + 1
		// a long line (minified code) is not matched, but still opens and closes comments and strings
		long := len(line) > MaxLineBytes
		trimmed := bytes.TrimLeft(line, " \t")
		indent := len(line) - len(trimmed)
		trimmed = bytes.TrimRight(trimmed, " \t\r")

		switch {
		case triple != "":
			if bytes.Count(line, []byte(triple))%2 == 1 {
				triple = ""
			}
			continue
		case inBlock:
			inBlock = !bytes.Contains(line, []byte("*/"))
			continue
		case len(trimmed) == 0:
			continue
		case l.hashLine && trimmed[0] == '#':
			continue
		case !l.hashLine && (bytes.HasPrefix(trimmed, []byte("//")) || trimmed[0] == '*'):
			continue
		case !l.hashLine && bytes.HasPrefix(trimmed, []byte("/*")):
			inBlock = !bytes.Contains(trimmed[2:], []byte("*/"))
			continue
		}

		for !long && len(stack) > 0 && indent <= stack[len(stack)-1].indent {
			stack = stack[:len(stack)-1]
		}
		var parent scope
		if len(stack) > 0 {
			parent = stack[len(stack)-1]
		}
		if first, _, _ := bytes.Cut(trimmed, []byte(" ")); !long && !l.skipFirsts[string(first)] {
			if sym, kind, ok := matchLine(l, line, indent, parent); ok {
				sym.Start += uint32(start)
				sym.End += uint32(start)
				syms = append(syms, sym)
				if kind.scope {
					stack = append(stack, scope{indent: indent, name: sym.Name, kind: sym.Kind})
				}
			}
		}

		if l.tripleStr {
			for _, d := range []string{`"""`, `'''`} {
				if bytes.Count(line, []byte(d))%2 == 1 {
					triple = d
					break
				}
			}
		}
	}
	return syms
}

func matchLine(l *lineLang, line []byte, indent int, parent scope) (Symbol, lineRule, bool) {
	for _, r := range l.rules {
		if (r.top && indent > 0) || (r.inClass && !classKinds[parent.kind]) {
			continue
		}
		m := r.re.FindSubmatchIndex(line)
		if m == nil {
			continue
		}
		ns, ne := m[len(m)-2], m[len(m)-1]
		name := string(line[ns:ne])
		if notNames[name] {
			continue
		}
		kind := r.kind
		if kind == "" {
			kind = r.kinds[string(line[m[2]:m[3]])]
		}
		if kind == "function" && classKinds[parent.kind] {
			kind = "method"
		}
		return Symbol{Name: name, Kind: kind, Parent: parent.name, Start: uint32(ns), End: uint32(ne)}, r, true
	}
	return Symbol{}, lineRule{}, false
}

const (
	jsName   = `([A-Za-z_$][\w$]*)`
	javaName = `([A-Za-z_$][\w$]*)`
	pyName   = `([A-Za-z_]\w*)`
)

var pythonLang = &lineLang{
	hashLine:  true,
	tripleStr: true,
	rules: []lineRule{
		{re: regexp.MustCompile(`^\s*(?:async\s+)?def\s+` + pyName), kind: "function", scope: true},
		{re: regexp.MustCompile(`^\s*class\s+` + pyName), kind: "class", scope: true},
		{re: regexp.MustCompile(`^([A-Z][A-Z0-9_]*)\s*(?::[^=]*)?=(?:[^=]|$)`), kind: "constant", top: true},
	},
}

var javaLang = &lineLang{
	skipFirsts: map[string]bool{
		"return": true, "new": true, "throw": true, "else": true, "if": true, "for": true, "while": true, "switch": true,
		"case": true, "do": true, "try": true, "catch": true, "yield": true, "assert": true, "import": true, "package": true,
	},
	rules: []lineRule{
		{
			re:    regexp.MustCompile(`^\s*(?:(?:public|protected|private|static|abstract|final|sealed|non-sealed|strictfp)\s+)*(class|interface|enum|record|@interface)\s+` + javaName),
			kinds: map[string]string{"class": "class", "interface": "interface", "enum": "enum", "record": "record", "@interface": "annotation"},
			scope: true,
		},
		{re: regexp.MustCompile(`^\s*(?:(?:public|protected|private)\s+)?(?:static\s+final|final\s+static)\s+[\w$.<>\[\], ?]+?\s+` + javaName + `\s*[=;]`), kind: "constant"},
		{re: regexp.MustCompile(`^\s*(?:(?:public|protected|private|static|abstract|final|synchronized|native|default|strictfp)\s+)*(?:<[^>]*>\s+)?[\w$.<>\[\], ?]+?\s+` + javaName + `\s*\(`), kind: "method", inClass: true, scope: true},
	},
}

var jsLang = &lineLang{
	rules: []lineRule{
		{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:declare\s+)?(?:async\s+)?function\b\s*\*?\s*` + jsName), kind: "function", scope: true},
		{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:declare\s+)?(?:abstract\s+)?class\s+` + jsName), kind: "class", scope: true},
		{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:declare\s+)?interface\s+` + jsName), kind: "interface", scope: true},
		{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:declare\s+)?type\s+` + jsName + `\s*(?:<[^=]*>)?\s*=`), kind: "type"},
		{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:declare\s+)?(?:const\s+)?enum\s+` + jsName), kind: "enum", scope: true},
		{re: regexp.MustCompile(`^\s*(?:export\s+)?(?:declare\s+)?(?:namespace|module)\s+` + jsName + `\s*\{`), kind: "namespace", scope: true},
		{re: regexp.MustCompile(`^(?:export\s+)?(const|let|var)\s+` + jsName), kinds: map[string]string{"const": "constant", "let": "variable", "var": "variable"}, top: true},
		{re: regexp.MustCompile(`^\s+(?:(?:public|private|protected|static|async|readonly|abstract|override|get|set)\s+)*\*?\s*(#?[A-Za-z_$][\w$]*)\s*(?:<[^>]*>)?\s*\([^)]*\)\s*(?::\s*[^{;]+)?\s*[{;]?\s*$`), kind: "method", inClass: true, scope: true},
	},
}

func extractPython(_ string, content []byte) []Symbol { return extractLines(content, pythonLang) }
func extractJava(_ string, content []byte) []Symbol   { return extractLines(content, javaLang) }
func extractJS(_ string, content []byte) []Symbol     { return extractLines(content, jsLang) }
