// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package git

import (
	"strings"

	"github.com/gobwas/glob"
	"github.com/gobwas/glob/syntax"
)

// BitbucketGlob turns an Ant-style Bitbucket pattern into a glob with separator "/": every special character is
// quoted except "*" and "?", which mean the same, and "**" also matches no segment, as in Ant.
func BitbucketGlob(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if c := p[i]; c != '*' && c != '?' && (syntax.Special(c) || c == ',' || c == '!') { // "," and "!" mean something in braces and classes
			b.WriteByte('\\')
		}
		b.WriteByte(p[i])
	}
	s := strings.ReplaceAll(b.String(), "/**/", "/{,**/}")
	if strings.HasPrefix(s, "**/") {
		s = "{,**/}" + s[3:]
	}
	if strings.HasSuffix(s, "/**") {
		s = s[:len(s)-3] + "{,/**}"
	}
	return s
}

// BitbucketBranchName is the branch rule name of one branch: the name, quoted when it holds glob characters.
func BitbucketBranchName(name string) string {
	if IsRuleNameSpecial(name) {
		return glob.QuoteMeta(name)
	}
	return name
}

// BitbucketPatternRule translates a Bitbucket ref pattern into the name of a branch rule that matches every branch the
// pattern matched, or more. Bitbucket matches a pattern against a suffix of the full ref, tags included (tags reports
// that), and appends "**" to a pattern ending in "/". ok is false for a pattern no branch rule can stand for: an empty
// one, or one of refs other than branches.
func BitbucketPatternRule(id string) (rule string, tags, ok bool) {
	if strings.HasSuffix(id, "/") {
		id += "**"
	}
	switch {
	case id == "" || id == "refs/heads/":
		return "", false, false
	case strings.HasPrefix(id, "refs/heads/"):
		return BitbucketGlob(strings.TrimPrefix(id, "refs/heads/")), false, true
	case strings.HasPrefix(id, "refs/"), strings.HasPrefix(id, "tags/"):
		return "", false, false
	case strings.HasPrefix(id, "heads/"):
		return "{" + BitbucketGlob(strings.TrimPrefix(id, "heads/")) + ",**/" + BitbucketGlob(id) + "}", false, true
	}
	return "{" + BitbucketGlob(id) + ",**/" + BitbucketGlob(id) + "}", true, true
}
