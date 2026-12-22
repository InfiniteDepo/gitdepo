// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package migrations

import (
	"strings"

	git_model "forgejo.org/models/git"
	linearglob "forgejo.org/modules/glob"
	api "forgejo.org/modules/structs"
)

// BitbucketBuildStates are Bitbucket's build states and the commit status states they are stored as.
var BitbucketBuildStates = map[string]api.CommitStatusState{
	"SUCCESSFUL": api.CommitStatusSuccess,
	"FAILED":     api.CommitStatusFailure,
	"INPROGRESS": api.CommitStatusPending,
	"CANCELLED":  api.CommitStatusError,
	"UNKNOWN":    api.CommitStatusWarning,
}

// BranchRulesOverlap reports whether two branch rule names could match the same branch. Plain names match case-insensitively; for
// two globs it compares their literal beginnings and ends, so it may answer true for globs that never match the
// same branch, but never false for globs that do.
func BranchRulesOverlap(a, b string) bool {
	aPlain, bPlain := !git_model.IsRuleNameSpecial(a), !git_model.IsRuleNameSpecial(b)
	switch {
	case aPlain && bPlain:
		return strings.EqualFold(a, b)
	case aPlain:
		return globMatchesFold(b, a)
	case bPlain:
		return globMatchesFold(a, b)
	}
	pa, sa := literalEnds(strings.ToLower(a))
	pb, sb := literalEnds(strings.ToLower(b))
	return (strings.HasPrefix(pa, pb) || strings.HasPrefix(pb, pa)) && (strings.HasSuffix(sa, sb) || strings.HasSuffix(sb, sa))
}

// globMatchesFold reports whether the glob could match a branch a plain rule name matches (any case of it). A
// character class can't be lowercased into a class of every case (a negated one, `[!a-z]`, matches "X" but not "x"),
// so a glob with one counts as matching.
func globMatchesFold(pattern, name string) bool {
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case '[':
			return true
		}
	}
	for _, p := range []string{pattern, strings.ToLower(pattern)} {
		g, err := linearglob.CompileExact(p, '/')
		if err != nil || g.MatchString(name) || g.MatchString(strings.ToLower(name)) {
			return true // a glob that doesn't compile can't be told apart
		}
	}
	return false
}

// literalEnds are the literal text a glob starts and ends with (escapes removed).
func literalEnds(g string) (prefix, suffix string) {
	var pre, suf strings.Builder
	literal := true
	for i := 0; i < len(g); i++ {
		c := g[i]
		if c == '\\' && i+1 < len(g) {
			i++
			c = g[i]
		} else if strings.IndexByte("*?[]{},\\", c) >= 0 {
			literal = false
			suf.Reset()
			continue
		}
		if literal {
			pre.WriteByte(c)
		}
		suf.WriteByte(c)
	}
	return pre.String(), suf.String()
}
