// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package dependency

import (
	"regexp"
	"strings"
)

func init() {
	register(&Format{Ecosystem: CocoaPods, match: func(b string) bool { return b == "Podfile.lock" }, parse: parsePodfileLock})
}

// The line forms of Podfile.lock, as CocoaPods' YAMLHelper writes it: block style, 2 spaces a level, sequences of
// scalars (an item that has children ends in `:`), maps whose keys may be Ruby symbols (`:path:`), double quotes
// where a plain scalar won't do. Every line must match one of them (see yamlgrammar.go).
var (
	podKey      = `(?:` + yScalar + `|:[a-z_]+)`
	podPairRe   = regexp.MustCompile(`^(` + podKey + `): (` + yScalar + `)$`) // key: value
	podKeyRe    = regexp.MustCompile(`^(` + podKey + `):$`)                   // key: (a block follows)
	podItemRe   = regexp.MustCompile(`^- (` + yScalar + `)(:?)$`)             // - item, or - item: (children follow)
	podSpecRe   = regexp.MustCompile(`^([^\s()]+) \(([^\s()]+)\)$`)           // a pod of PODS: Name/Subspec (1.2.3)
	podDependRe = regexp.MustCompile(`^([^\s()]+)(?: \((.+)\))?$`)            // a pod of DEPENDENCIES: Name (~> 1.0), Name (from `x`)
)

// parsePodfileLock reads the pods of a Podfile.lock. Each pod of PODS is a row, named by its root pod: a subspec
// (`Firebase/Core`) is part of the pod `Firebase` at the same version. A pod whose EXTERNAL SOURCES entry is a `:path`
// is part of the repository (a development pod, a React Native module from node_modules), not a dependency; one from
// `:git` or `:podspec` is. The direct pods are the ones DEPENDENCIES lists (what the Podfile asks for).
func parsePodfileLock(s *sink, data []byte, _ Finder) error {
	type pod struct{ name, version string }
	var pods []pod
	direct, local := map[string]bool{}, map[string]bool{}
	var block yamlBlock
	section, external := "", "" // the top-level key, and the pod of EXTERNAL SOURCES the lines below belong to
	sc := newYAMLScanner(s, data)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		indent, rest := lineIndent(line)
		var key, value string
		opens, item := false, false
		if m := podItemRe.FindStringSubmatch(rest); m != nil {
			value, opens, item = unquoteYAML(m[1]), m[2] == ":", true
		} else if m := podKeyRe.FindStringSubmatch(rest); m != nil {
			key, opens = unquoteYAML(m[1]), true
		} else if m := podPairRe.FindStringSubmatch(rest); m != nil {
			key, value = unquoteYAML(m[1]), unquoteYAML(m[2])
		} else {
			return parseErr("Podfile.lock: line %d", sc.n)
		}
		if !block.line(indent, opens) {
			return parseErr("Podfile.lock: indentation at line %d", sc.n)
		}
		if indent == 0 {
			if item {
				return parseErr("Podfile.lock: line %d", sc.n)
			}
			section, external = key, ""
			continue
		}
		switch {
		case section == "PODS" && indent == 2:
			m := podSpecRe.FindStringSubmatch(value)
			if !item || m == nil {
				return parseErr("Podfile.lock: pod at line %d", sc.n)
			}
			if err := s.entry(); err != nil {
				return err
			}
			pods = append(pods, pod{podRoot(m[1]), m[2]})
		case section == "DEPENDENCIES" && indent == 2:
			m := podDependRe.FindStringSubmatch(value)
			if !item || m == nil {
				return parseErr("Podfile.lock: dependency at line %d", sc.n)
			}
			if err := s.entry(); err != nil {
				return err
			}
			direct[podRoot(m[1])] = true
		case section == "EXTERNAL SOURCES" && indent == 2:
			if item || !opens {
				return parseErr("Podfile.lock: external source at line %d", sc.n)
			}
			external = podRoot(key)
		case section == "EXTERNAL SOURCES" && indent == 4 && key == ":path":
			if err := s.entry(); err != nil {
				return err
			}
			local[external] = true
		}
	}
	if err := sc.Err(); err != nil {
		return scanErr(err, "Podfile.lock")
	}
	if !block.end() {
		return parseErr("Podfile.lock: ends after a key")
	}
	for _, p := range pods {
		if local[p.name] {
			continue
		}
		if err := s.emit(Dependency{Name: p.name, Version: p.version, Direct: direct[p.name]}); err != nil {
			return err
		}
	}
	return nil
}

// podRoot is the pod a subspec belongs to: `Firebase/Core` is part of `Firebase`.
func podRoot(name string) string {
	root, _, _ := strings.Cut(name, "/")
	return root
}
