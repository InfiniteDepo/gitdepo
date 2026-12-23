// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package dependency

import (
	"regexp"
	"strings"
)

func init() {
	register(&Format{Ecosystem: Maven, match: func(b string) bool { return b == "gradle.lockfile" || b == "buildscript-gradle.lockfile" }, parse: parseGradleLock})
}

// a locked module: group:artifact:version=configurations (the list is empty for a module of no configuration)
var gradleLine = regexp.MustCompile(`^([^:=\s]+):([^:=\s]+):([^:=\s]+)=([A-Za-z0-9_,.-]*)$`)

var gradleEmpty = regexp.MustCompile(`^empty=[A-Za-z0-9_,.-]*$`)

// parseGradleLock reads a Gradle dependency lock file (gradle.lockfile, or buildscript-gradle.lockfile for the build
// script's classpath): one `group:artifact:version=configurations` line per module, comments and one `empty=` line
// naming the configurations without modules. Gradle writes nothing else, so any other line is a parse error. The
// lock file doesn't tell what the build script asks for (that is code, not read), so no row is direct.
func parseGradleLock(s *sink, data []byte, _ Finder) error {
	sc := newScanner(s, data)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || gradleEmpty.MatchString(line) {
			continue
		}
		m := gradleLine.FindStringSubmatch(line)
		if m == nil {
			return parseErr("gradle.lockfile: line %d", sc.n)
		}
		if err := s.emit(Dependency{Name: m[1] + ":" + m[2], Version: m[3]}); err != nil {
			return err
		}
	}
	return scanErr(sc.Err(), "gradle.lockfile")
}
