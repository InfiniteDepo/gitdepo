// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package dependency

import "strings"

func init() {
	register(&Format{Ecosystem: Pub, match: func(b string) bool { return b == "pubspec.lock" }, parse: parsePubspecLock})
}

// pubPackage is the package of pubspec.lock being read: its fields, and which of them were given.
type pubPackage struct {
	name, dependency, source, version string
	url                               string // description.url: the repository a hosted package comes from
	field                             string // the field the lines below belong to
	given                             map[string]bool
}

// pubPublic are the URLs of the public repository, pub.dev (pub.dartlang.org before 2022).
var pubPublic = map[string]bool{"https://pub.dev": true, "https://pub.dartlang.org": true}

// emit writes the row of the package (if it is one) once all its fields were read.
func (p *pubPackage) emit(s *sink) error {
	var direct bool
	switch p.dependency {
	case "direct main", "direct dev", "direct overridden":
		direct = true
	case "transitive":
	default:
		return parseErr("pubspec.lock: dependency kind")
	}
	switch p.source {
	case "hosted":
		if !pubPublic[strings.TrimSuffix(p.url, "/")] { // another repository: its names aren't pub.dev's
			s.info.Unread++
			return nil
		}
	case "git":
	case "path", "sdk":
		return nil
	default:
		return parseErr("pubspec.lock: source")
	}
	return s.emit(Dependency{Name: p.name, Version: p.version, Direct: direct})
}

// parsePubspecLock reads the packages of a pubspec.lock, written by dart pub: a block map of package name to its
// dependency kind, description, source and version, every line one of the anchored YAML forms of yamlgrammar.go.
// Packages from pub.dev or another hosted repository and from git are rows; a package from a path is part of the
// repository and one from the SDK (flutter, flutter_test) part of the toolchain, neither a dependency. The direct
// packages are the ones pub marks `direct main`, `direct dev` or `direct overridden`. A hosted package of another
// repository than pub.dev (a private one, or a mirror) is counted as not read, as its name may mean another package
// there, so the page says the file was read in part. An unknown source or
// dependency kind, a field given twice and a version YAML would not read as text refuse the file.
func parsePubspecLock(s *sink, data []byte, _ Finder) error {
	var cur *pubPackage // the package being read; written out when the next one (or another section) starts
	finish := func() error {
		p := cur
		cur = nil
		if p == nil {
			return nil
		}
		return p.emit(s)
	}
	var block yamlBlock
	section := ""
	seen := map[string]bool{}
	given := map[string]bool{} // reused for every package
	sc := newYAMLScanner(s, data)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || line[0] == '#' {
			continue
		}
		indent, rest := lineIndent(line)
		var rawKey, rawValue string
		opens := false
		if m := pnpmKeyRe.FindStringSubmatch(rest); m != nil {
			rawKey, opens = m[1], true
		} else if m := pnpmPairRe.FindStringSubmatch(rest); m != nil {
			rawKey, rawValue = m[1], m[2]
		} else {
			return parseErr("pubspec.lock: line %d", sc.n)
		}
		if !block.line(indent, opens) {
			return parseErr("pubspec.lock: indentation at line %d", sc.n)
		}
		key := unquoteYAML(rawKey)
		switch {
		case indent == 0:
			if seen[key] {
				return parseErr("pubspec.lock: %s given twice", key)
			}
			seen[key] = true
			if err := finish(); err != nil {
				return err
			}
			section = key
		case section != "packages":
		case indent == 2:
			if !opens {
				return parseErr("pubspec.lock: package at line %d", sc.n)
			}
			if err := s.entry(); err != nil {
				return err
			}
			if seen["packages\x00"+key] {
				return parseErr("pubspec.lock: package given twice")
			}
			seen["packages\x00"+key] = true
			if err := finish(); err != nil {
				return err
			}
			clear(given)
			cur = &pubPackage{name: key, given: given}
		case indent == 4:
			if cur.given[key] {
				return parseErr("pubspec.lock: %s given twice", key)
			}
			cur.given[key] = true
			cur.field = key
			if opens || rawValue[0] == '[' || rawValue[0] == '{' {
				if key != "description" {
					return parseErr("pubspec.lock: %s", key)
				}
				continue
			}
			if plainTyped(rawValue) && key != "description" {
				return parseErr("pubspec.lock: %s is no text", key)
			}
			switch v := unquoteYAML(rawValue); key {
			case "dependency":
				cur.dependency = v
			case "source":
				cur.source = v
			case "version":
				cur.version = v
			}
		case indent == 6 && cur.field == "description" && key == "url":
			if opens || cur.given["description.url"] || plainTyped(rawValue) {
				return parseErr("pubspec.lock: description url")
			}
			cur.given["description.url"] = true
			cur.url = unquoteYAML(rawValue)
		}
	}
	if err := sc.Err(); err != nil {
		return scanErr(err, "pubspec.lock")
	}
	if !block.end() {
		return parseErr("pubspec.lock: ends after a key")
	}
	return finish()
}
