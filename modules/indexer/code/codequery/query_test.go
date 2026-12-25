// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: MIT

package codequery

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// show writes a node as text: "lit", /re/, AND(...), OR(...), NOT(...).
func show(n *Node) string {
	switch n.Kind {
	case Term:
		if n.Regex {
			return "/" + n.Value + "/"
		}
		return `"` + n.Value + `"`
	case Not:
		return "NOT(" + show(n.Sub[0]) + ")"
	}
	parts := make([]string, 0, len(n.Sub))
	for _, s := range n.Sub {
		parts = append(parts, show(s))
	}
	return map[Kind]string{And: "AND", Or: "OR"}[n.Kind] + "(" + strings.Join(parts, " ") + ")"
}

func TestParseContent(t *testing.T) {
	for _, c := range []struct {
		in   string
		bare Bare
		want string
	}{
		{"foo", Phrase, `"foo"`},
		{"foo  bar", Phrase, `"foo  bar"`}, // a phrase keeps its spaces, as the exact mode did
		{"if (x) {", Phrase, `"if (x) {"`}, // parentheses are code without operators
		{"fmt.Println(", Phrase, `"fmt.Println("`},
		{"std::vector", Phrase, `"std::vector"`}, // not a filter name
		{"-1", Phrase, `"-1"`},
		{"/usr/bin", Phrase, `"/usr/bin"`},       // no closing slash: a word
		{"/usr/bin/ x", Phrase, `"/usr/bin/ x"`}, // a slash inside: a word
		{"x / y / z", Phrase, `"x / y / z"`},     // spaces inside the slashes: words
		{"a/b/ c", Phrase, `"a/b/ c"`},
		{`/a\/b/ c`, Phrase, `AND(/a/b/ "c")`},
		{"/ab/ OR c", Phrase, `OR(/ab/ "c")`},
		{"/a b/", Phrase, `/a b/`}, // a space within it is part of it
		{"foo bar", Words, `OR("foo" "bar")`},
		{"foo (bar)", Regex, `/foo (bar)/`},
		{"foo OR bar)", Phrase, `OR("foo" "bar)")`}, // closes no group: code
		{`foo OR "a b"`, Regex, `/foo OR "a b"/`},   // regex mode reads only filters
		{`"a b"`, Phrase, `"a b"`},
		{`"say \"hi\" \\"`, Phrase, `"say "hi" \"`},
		{`/fo+\/x/`, Phrase, `/fo+/x/`},
		{`/a\.b/`, Phrase, `/a\.b/`},
		{"foo AND bar", Phrase, `AND("foo" "bar")`},
		{"foo OR bar baz", Phrase, `OR("foo" "bar baz")`},
		{"foo bar OR baz", Words, `OR("foo" "bar" "baz")`},
		{"a OR b AND c", Phrase, `OR("a" AND("b" "c"))`},
		{"(a OR b) c", Phrase, `AND(OR("a" "b") "c")`},
		{"(a OR b)", Phrase, `OR("a" "b")`},
		{"((a)) OR b", Phrase, `OR("a" "b")`},
		{"foo NOT bar", Phrase, `AND("foo" NOT("bar"))`},
		{"foo NOT (bar OR baz)", Phrase, `AND("foo" NOT(OR("bar" "baz")))`},
		{"(f(x) OR g)", Phrase, `OR("f(x)" "g")`},
		{`("a" OR /b/)`, Phrase, `OR("a" /b/)`},
		{"foo lang:go bar", Phrase, `AND("foo" "bar")`},
		{"or and not", Phrase, `"or and not"`}, // operators are uppercase
		// exact mode reads a malformed quote or slash as code, not as an error or a regex
		{`"use strict";`, Phrase, `""use strict";"`},
		{`"name": 1`, Phrase, `""name": 1"`},
		{`"foo`, Phrase, `""foo"`},
		{`"a"b`, Phrase, `""a"b"`},
		{"/* comment */", Phrase, `"/* comment */"`},
		{"/(/", Phrase, `"/(/"`},
		{"x /* a */ OR y", Phrase, `OR("x /* a */" "y")`},
		// filters beside an OR apply to the whole query
		{"a OR b lang:go", Phrase, `OR("a" "b")`},
		{"repo:x a OR b c", Phrase, `OR("a" "b c")`},
		// regex mode: the text around filters is one regular expression
		{`func lang:go \w+`, Regex, `/func \w+/`},
		{`type\:\w+`, Regex, `/type\:\w+/`},
	} {
		q, err := Parse(c.in, c.bare)
		require.NoError(t, err, c.in)
		assert.Equal(t, c.want, show(q.Content), c.in)
	}
}

func TestParseFilters(t *testing.T) {
	q, err := Parse(`foo repo:^org/a$ -repo:fork repo:org/proj/b file:\.go$ path:cmd/ -file:_test\.go$ lang:golang lang:"plain text" case:yes branch:dev`, Phrase)
	require.NoError(t, err)
	assert.Equal(t, `"foo"`, show(q.Content))
	assert.Equal(t, []string{"^org/a$", "org/proj/b"}, q.Repos)
	assert.Equal(t, []string{"fork"}, q.NotRepos)
	assert.Equal(t, []string{`\.go$`, "cmd/"}, q.Files)
	assert.Equal(t, []string{`_test\.go$`}, q.NotFiles)
	assert.Equal(t, []string{"Go", "Plain Text"}, q.Langs)
	assert.Equal(t, CaseYes, q.Case)
	assert.Equal(t, "dev", q.Branch)
	assert.False(t, q.PathOnly)

	q, err = Parse("main type:file rev:v1 case:no LANG:JavaScript", Phrase)
	require.NoError(t, err)
	assert.True(t, q.PathOnly)
	assert.Equal(t, "v1", q.Branch)
	assert.Equal(t, CaseNo, q.Case)
	assert.Equal(t, []string{"JavaScript"}, q.Langs)

	q, err = Parse("Foo", Phrase)
	require.NoError(t, err)
	assert.Equal(t, CaseAuto, q.Case)

	// a filter's own parentheses, and groups closed after a filter of the top level
	q, err = Parse(`(a OR b) file:(x|y)`, Phrase)
	require.NoError(t, err)
	assert.Equal(t, []string{"(x|y)"}, q.Files)

	// filters in regex mode
	q, err = Parse(`func\s+\w+ lang:go`, Regex)
	require.NoError(t, err)
	assert.Equal(t, `/func\s+\w+/`, show(q.Content))
	assert.Equal(t, []string{"Go"}, q.Langs)
	assert.True(t, q.HasRegex())

	// "type:" without a value is text (TypeScript), as is an unknown name
	q, err = Parse("type: string", Phrase)
	require.NoError(t, err)
	assert.Equal(t, `"type: string"`, show(q.Content))
	q, err = Parse("http://x", Phrase)
	require.NoError(t, err)
	assert.Equal(t, `"http://x"`, show(q.Content))
}

func TestParseErrors(t *testing.T) {
	for in, want := range map[string]string{
		"":                              "empty",
		"   ":                           "empty",
		"lang:go":                       "only filters",
		`""`:                            "empty term",
		"/a/ foo":                       "", // valid: checked below
		"foo AND":                       "AND needs a term",
		"AND foo":                       "AND needs a term",
		"foo AND AND bar":               "AND needs a term",
		"foo OR":                        "need a term",
		"(foo OR bar":                   "not closed",
		") OR a":                        "", // a word
		"NOT foo":                       "not negated",
		"foo OR NOT bar":                "not negated",
		"NOT":                           "NOT needs a term",
		"(foo OR lang:go)":              "can't be inside",
		"(a repo:x) OR b":               "can't be inside",
		"(a repo:x) AND b":              "can't be inside",
		"foo OR lang:go":                "need a term on each side",
		"foo OR lang:go bar":            "", // lang: applies to the whole query
		"a lang:go OR b lang:rust":      "lang: filters apply to the whole query",
		"a repo:x OR b repo:y":          "repo: filters apply to the whole query",
		"a lang:go lang:rust OR b":      "", // one place
		"a repo:x OR b -repo:y":         "", // other kinds
		"a -file:x OR b c OR d -file:y": "-file: filters apply",
		"foo NOT repo:x":                "can't be inside",
		"foo -lang:go":                  "only -repo: and -file:",
		"foo -case:yes":                 "only -repo: and -file:",
		"foo repo:(":                    "not a valid regular expression",
		"foo -file:[":                   "not a valid regular expression",
		"foo case:maybe":                "case: takes yes, no or auto",
		"foo case:yes case:no":          "case: is given twice",
		"foo branch:a rev:b":            "branch: is given twice",
		"foo type:symbol":               "type:symbol is not supported yet",
		"foo type:string":               "not a type",
		`foo lang:""`:                   "needs a value",
		"foo AND (a OR (b OR (c OR (d OR (e f)))))": "nested more than",
		"NOT NOT NOT NOT NOT a b":                   "nested more than",
	} {
		_, err := Parse(in, Phrase)
		if want == "" {
			require.NoError(t, err, in)
			continue
		}
		require.ErrorIs(t, err, ErrInvalid, in)
		assert.Contains(t, err.Error(), want, in)
	}
}

// The union and fuzzy modes keep refusing malformed quotes and regular expressions.
func TestParseErrorsWords(t *testing.T) {
	for in, want := range map[string]string{
		`"foo`: "quote is not closed",
		`"a"b`: "followed by a space",
		"/(/":  "not a valid regular expression",
	} {
		_, err := Parse(in, Words)
		require.ErrorIs(t, err, ErrInvalid, in)
		assert.Contains(t, err.Error(), want, in)
	}
	_, err := Parse(`type:\w+`, Regex)
	require.ErrorContains(t, err, "not a type", "a filter name at the start of a regex needs type\\:")
}

func TestParseLimits(t *testing.T) {
	words := strings.Repeat("w ", MaxTerms)
	_, err := Parse(words, Words)
	require.NoError(t, err)
	_, err = Parse(words+"x", Words)
	require.ErrorIs(t, err, ErrInvalid)

	terms := strings.TrimSuffix(strings.Repeat("w OR ", MaxTerms), " OR ")
	_, err = Parse(terms, Phrase)
	require.NoError(t, err)
	_, err = Parse(terms+" lang:go", Phrase) // filters count too
	require.ErrorContains(t, err, "more than 16 terms")

	nested := strings.Repeat("(", MaxDepth) + "a OR b" + strings.Repeat(")", MaxDepth)
	_, err = Parse(nested, Phrase)
	require.NoError(t, err)
	_, err = Parse("("+nested+")", Phrase)
	require.ErrorContains(t, err, "nested more than")
}
