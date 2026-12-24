// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package dependency

import (
	"errors"
	"io"
	"net/url"
	"regexp"
	"strings"
)

func init() {
	register(&Format{Ecosystem: SwiftURL, match: func(b string) bool { return b == "Package.resolved" }, parse: parsePackageResolved})
}

// swiftPin is one pin of a Package.resolved, version 1 (package, repositoryURL) or 2 and 3 (identity, kind, location).
type swiftPin struct {
	location, kind, version string
}

// parsePackageResolved reads the pins of a Package.resolved, versions 1 to 3 (written by SwiftPM and Xcode). A pin
// of a remote repository is a row named by its URL as OSV names SwiftURL packages (`github.com/apple/swift-nio`:
// no scheme, user or `.git`), with the version it is pinned to, or none when it follows a branch or a revision. A pin
// of a local repository or a directory is part of the project, not a dependency. A pin of a package registry
// (`registry`: no URL) can't be named in this ecosystem: it is counted as not read, so the page says the file was
// read only in part. Package.resolved doesn't say what Package.swift asks for (that is code, not read), so no row is
// direct. A key given twice, an unknown file version and anything after the document refuse the file.
func parsePackageResolved(s *sink, data []byte, _ Finder) error {
	j := newJSONStream(s, data)
	var version float64
	var pins []swiftPin
	readPins := func() error {
		ok, err := j.array(func() error {
			if err := s.entry(); err != nil {
				return err
			}
			p, err := readSwiftPin(j)
			pins = append(pins, p)
			return err
		})
		if err == nil && !ok {
			err = parseErr("Package.resolved: pins")
		}
		return err
	}
	seen := map[string]bool{}
	ok, err := j.object(func(key string) error {
		if seen[key] {
			return parseErr("Package.resolved: %s given twice", key)
		}
		seen[key] = true
		switch key {
		case "version":
			t, err := j.tok()
			if err != nil {
				return err
			}
			v, isNum := t.(float64)
			if !isNum {
				return parseErr("Package.resolved: version")
			}
			version = v
			return nil
		case "pins":
			return readPins()
		case "object": // version 1
			inner := map[string]bool{}
			ok, err := j.object(func(k string) error {
				if inner[k] {
					return parseErr("Package.resolved: %s given twice", k)
				}
				inner[k] = true
				if k != "pins" {
					return j.skip()
				}
				return readPins()
			})
			if err == nil && !ok {
				err = parseErr("Package.resolved: object")
			}
			return err
		}
		return j.skip()
	})
	if err == nil && !ok {
		err = parseErr("Package.resolved")
	}
	if err == nil {
		if _, end := j.dec.Token(); !errors.Is(end, io.EOF) {
			err = parseErr("Package.resolved: data after the document")
		}
	}
	if err != nil {
		if isLimit(err) || s.ctx.Err() != nil || errors.Is(err, ErrParse) {
			return err
		}
		return parseErr("Package.resolved")
	}
	// version 1 keeps its pins under "object", 2 and 3 at the top
	if v1 := version == 1; v1 != seen["object"] || v1 == seen["pins"] || version != 1 && version != 2 && version != 3 {
		return parseErr("Package.resolved: version %v", version)
	}
	for _, p := range pins {
		switch p.kind {
		case "localSourceControl", "fileSystem":
			continue
		case "registry":
			s.info.Unread++
			continue
		case "remoteSourceControl", "": // version 1 has no kind: every pin is a repository
		default:
			return parseErr("Package.resolved: kind")
		}
		name, ok := swiftURLName(p.location)
		if !ok {
			if strings.HasPrefix(p.location, "/") || strings.HasPrefix(p.location, "file:") {
				continue // version 1: a local repository
			}
			return parseErr("Package.resolved: location")
		}
		if err := s.emit(Dependency{Name: name, Version: p.version}); err != nil {
			return err
		}
	}
	return nil
}

// readSwiftPin reads one pin; a field that isn't a string (or null where SwiftPM writes null) is a parse error.
func readSwiftPin(j *jsonStream) (p swiftPin, err error) {
	seen := map[string]bool{}
	str := func(dst *string, nullable bool) error {
		t, err := j.tok()
		if err != nil {
			return err
		}
		switch v := t.(type) {
		case string:
			*dst = v
			return nil
		case nil:
			if nullable {
				return nil
			}
		}
		return parseErr("Package.resolved: pin field")
	}
	once := func(k string) error {
		if seen[k] {
			return parseErr("Package.resolved: %s given twice", k)
		}
		seen[k] = true
		return nil
	}
	ok, err := j.object(func(key string) error {
		if err := once(key); err != nil {
			return err
		}
		switch key {
		case "location", "repositoryURL":
			if seen["location"] && seen["repositoryURL"] {
				return parseErr("Package.resolved: two locations")
			}
			return str(&p.location, false)
		case "kind":
			return str(&p.kind, false)
		case "state":
			ok, err := j.object(func(k string) error {
				if err := once("state." + k); err != nil {
					return err
				}
				if k == "version" {
					return str(&p.version, true)
				}
				return j.skip()
			})
			if err == nil && !ok {
				err = parseErr("Package.resolved: state")
			}
			return err
		}
		return j.skip()
	})
	if err == nil && !ok {
		err = parseErr("Package.resolved: pin")
	}
	return p, err
}

// scpLike is git's `user@host:path` form of an SSH URL.
var scpLike = regexp.MustCompile(`^[A-Za-z0-9._-]+@([A-Za-z0-9.-]+):([^/].*)$`)

// swiftDefaultPorts are the schemes of a remote repository and their default ports.
var swiftDefaultPorts = map[string]string{"https": "443", "http": "80", "ssh": "22", "git": "9418"}

var swiftHost = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]+)?$`)

// swiftURLName turns the URL of a pin into the name OSV gives a SwiftURL package: the host (in lowercase) and the
// path, without the scheme, the user, a trailing slash or ".git". ok is false for anything that isn't the URL of a
// remote repository (a local path, a file: URL, a query or a fragment, an empty path). A port is kept only when it
// isn't the scheme's default.
func swiftURLName(loc string) (string, bool) {
	var host, p string
	if m := scpLike.FindStringSubmatch(loc); m != nil {
		host, p = m[1], m[2]
	} else {
		u, err := url.Parse(loc)
		if err != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" {
			return "", false
		}
		defaultPort, known := swiftDefaultPorts[u.Scheme]
		if !known {
			return "", false
		}
		host, p = u.Host, u.Path
		if u.Port() == defaultPort { // github.com:443 is github.com
			host = u.Hostname()
		}
	}
	host = strings.ToLower(host)
	p = strings.TrimSuffix(strings.TrimSuffix(strings.Trim(p, "/"), "/"), ".git")
	if !swiftHost.MatchString(host) || p == "" || strings.Contains(p, "//") || strings.Contains("/"+p+"/", "/../") || strings.Contains("/"+p+"/", "/./") {
		return "", false
	}
	return host + "/" + p, true
}
