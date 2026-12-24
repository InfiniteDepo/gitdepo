// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package dependency

import (
	"regexp"
)

func init() {
	register(&Format{Ecosystem: Hex, match: func(b string) bool { return b == "mix.lock" }, parse: parseMixLock})
}

var (
	mixAtom = `[a-z_][a-zA-Z0-9_]*`
	// an entry of the map, one per line as mix writes it: "app": {:scm, ...},
	mixEntryRe = regexp.MustCompile(`^  "(` + mixAtom + `)": \{:(` + mixAtom + `), (.*)\},?$`)
	// the rest of a hex entry: :package, "version", then (since mix 1.4) the checksum and more
	mixHexRe = regexp.MustCompile(`^:(` + mixAtom + `), "([^"\\]+)"(?:, "[0-9a-f]+"(?:, .*)?)?$`)
	// the repository of a hex entry, after its managers and dependencies (mix 1.6 and later; before, only hexpm)
	mixRepoRe = regexp.MustCompile(`\], "([^"\\]+)"(?:, "[0-9a-f]+")?$`)
	// a git entry: "url", "revision", options
	mixGitRe = regexp.MustCompile(`^"[^"\\]+", "[0-9a-f]+", \[.*\]$`)
)

// parseMixLock reads a mix.lock: an Elixir map with one entry per line. A hex entry is a row named by its hex
// package (`{:hex, :package, "1.2.3", ...}`, which may differ from the application name the map is keyed by), a git
// entry a row named by its application, without a version (it is pinned to a revision). Only packages of the public
// repository (hexpm) have their public name: one of an organization (`hexpm:org`) or another repository is counted
// as not read, so the page says the file was read in part. mix.lock doesn't say what
// mix.exs asks for (that is code, not read), so no row is direct. Any other line, and an entry of another SCM,
// refuse the file: what mix writes is a closed set of forms.
func parseMixLock(s *sink, data []byte, _ Finder) error {
	sc := newScanner(s, data)
	opened, closed := false, false
	seen := map[string]bool{}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case closed:
			if line != "" {
				return parseErr("mix.lock: data after the map")
			}
			continue
		case !opened:
			switch line {
			case "%{":
				opened = true
			case "%{}":
				opened, closed = true, true
			default:
				return parseErr("mix.lock: no map")
			}
			continue
		case line == "}":
			closed = true
			continue
		}
		m := mixEntryRe.FindStringSubmatch(line)
		if m == nil {
			return parseErr("mix.lock: line %d", sc.n)
		}
		if seen[m[1]] {
			return parseErr("mix.lock: %s given twice", m[1]) // Elixir keeps the last one
		}
		seen[m[1]] = true
		if err := s.entry(); err != nil {
			return err
		}
		var d Dependency
		switch m[2] {
		case "hex":
			h := mixHexRe.FindStringSubmatch(m[3])
			if h == nil {
				return parseErr("mix.lock: hex entry at line %d", sc.n)
			}
			if r := mixRepoRe.FindStringSubmatch(m[3]); r != nil && r[1] != "hexpm" {
				s.info.Unread++
				continue
			}
			d = Dependency{Name: h[1], Version: h[2]}
		case "git":
			if !mixGitRe.MatchString(m[3]) {
				return parseErr("mix.lock: git entry at line %d", sc.n)
			}
			d = Dependency{Name: m[1]}
		default:
			return parseErr("mix.lock: entry of %s at line %d", m[2], sc.n)
		}
		if err := s.emit(d); err != nil {
			return err
		}
	}
	if err := sc.Err(); err != nil {
		return scanErr(err, "mix.lock")
	}
	if !closed {
		return parseErr("mix.lock: the map doesn't end")
	}
	return nil
}
