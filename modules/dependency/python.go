// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package dependency

import (
	"path"
	"regexp"
	"slices"
	"strings"
)

func init() {
	register(&Format{Ecosystem: PyPI, Small: true, match: isRequirementsName, parse: parseRequirements})
	register(&Format{Ecosystem: PyPI, match: func(b string) bool { return b == "poetry.lock" }, parse: parsePoetryLock})
	register(&Format{Ecosystem: PyPI, match: func(b string) bool { return b == "uv.lock" }, parse: parseUVLock})
	register(&Format{Ecosystem: PyPI, match: func(b string) bool { return b == "pdm.lock" }, parse: parsePDMLock})
}

var pyName = `[A-Za-z0-9][A-Za-z0-9._-]*`

// a requirement: name, optional [extras], then nothing or a version specifier (markers and options are cut before)
var reqLine = regexp.MustCompile(`^(` + pyName + `)\s*(?:\[[^\]]*\])?\s*(.*)$`)

var reqPin = regexp.MustCompile(`^===?\s*([A-Za-z0-9][A-Za-z0-9._+!-]*)$`)

// isRequirementsName is requirements.txt, requirements-dev.txt, dev-requirements.txt and the like.
func isRequirementsName(b string) bool {
	return strings.HasSuffix(b, ".txt") && (strings.HasPrefix(b, "requirements") || strings.HasSuffix(b, "-requirements.txt"))
}

// parseRequirements reads the requirements of a pip file. A requirement pinned to one version (`name==1.2.3`, also
// with a marker or a --hash option on the line) is stored with that version; one with a range or a bare name is
// stored with an empty version, since the file doesn't fix it. Options (`-r`, `-c`, `--index-url`, ...), URLs and
// comments are ignored: nothing is followed or fetched.
func parseRequirements(s *sink, data []byte, _ Finder) error {
	sc := newScanner(s, data)
	for sc.Scan() {
		line := sc.Text()
		if i := strings.Index(line, " #"); i >= 0 {
			line = line[:i]
		}
		line = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), "\\"))
		if line == "" || line[0] == '#' || line[0] == '-' {
			continue
		}
		if i := strings.Index(line, " --"); i >= 0 { // per-requirement options such as --hash
			line = strings.TrimSpace(line[:i])
		}
		d, ok := pyRequirement(line)
		if !ok {
			continue
		}
		if err := s.emit(d); err != nil {
			return err
		}
	}
	return scanErr(sc.Err(), "requirements.txt")
}

// pyRequirement reads one PEP 508 requirement (a requirements.txt line without its options, or an entry of a
// pyproject.toml array): the name, the version if it is pinned to one (`==1.2.3`) and the specifier as written.
// ok is false for a direct reference (`name @ url`), a path or a URL, and for anything that isn't a requirement.
func pyRequirement(line string) (d Dependency, ok bool) {
	if i := strings.Index(line, ";"); i >= 0 { // environment marker
		line = strings.TrimSpace(line[:i])
	}
	m := reqLine.FindStringSubmatch(line)
	if m == nil {
		return d, false
	}
	spec := strings.TrimSpace(m[2])
	if strings.HasPrefix(spec, "(") && strings.HasSuffix(spec, ")") { // the older `name (>=1.0)`
		spec = strings.TrimSpace(spec[1 : len(spec)-1])
	}
	d = Dependency{Name: m[1], Direct: true, Requirement: spec}
	switch {
	case spec == "":
	case spec[0] == '<' || spec[0] == '>' || spec[0] == '!' || spec[0] == '~' || spec[0] == '=':
		if p := reqPin.FindStringSubmatch(spec); p != nil && !strings.Contains(p[1], "*") {
			d.Version = p[1]
		}
	default:
		return d, false // `name @ url`, a path, a URL
	}
	return d, !requirementIsFile(d.Name)
}

// requirementIsFile tells a local archive or wheel (pip accepts `foo-1.0-py3-none-any.whl` and `./x.tar.gz`) from a
// package name.
func requirementIsFile(name string) bool {
	l := strings.ToLower(name)
	for _, ext := range []string{".whl", ".tar.gz", ".tgz", ".zip", ".tar.bz2", ".tar.xz", ".egg"} {
		if strings.HasSuffix(l, ext) {
			return true
		}
	}
	return false
}

// parsePoetryLock reads the [[package]] tables of poetry.lock. The lock file doesn't say what the project asks for,
// so the direct packages come from the pyproject.toml next to it, if there is one.
func parsePoetryLock(s *sink, data []byte, find Finder) error {
	direct := pyprojectDirect(s, find)
	var cur *Dependency
	inPackage, inSource, onDisk := false, false, false
	flush := func() error {
		var err error
		if cur != nil && cur.Name != "" && !onDisk {
			cur.Direct = direct[normalizePyName(cur.Name)]
			err = s.emit(*cur)
		}
		cur, onDisk = nil, false
		return err
	}
	sc := newScanner(s, data)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "[[package]]":
			if err := flush(); err != nil {
				return err
			}
			cur, inPackage, inSource = &Dependency{}, true, false
		case strings.HasPrefix(line, "["):
			inPackage, inSource = false, line == "[package.source]" // [package.dependencies], [metadata], ...
		case inSource && cur != nil:
			if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "type" {
				// a package from a directory or a file on the disk is part of the project, not a dependency
				onDisk = onDisk || tomlString(v) == "directory" || tomlString(v) == "file"
			}
		case inPackage && cur != nil:
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			switch strings.TrimSpace(k) {
			case "name":
				cur.Name = tomlString(v)
			case "version":
				cur.Version = tomlString(v)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return scanErr(err, "poetry.lock")
	}
	return flush()
}

func tomlString(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return ""
}

func normalizePyName(n string) string {
	return strings.ToLower(strings.NewReplacer("_", "-", ".", "-").Replace(n))
}

// pyprojectDeps returns the normalized names a pyproject.toml asks for, as the reader without a lock file reads
// them (parsePyproject); a file it can't read marks nothing direct.
func pyprojectDeps(s *sink, data []byte) map[string]bool {
	out := map[string]bool{}
	if data == nil {
		return out
	}
	h := newSink(s.ctx, maxHelperKeys)
	if parsePyproject(h, data, nil) != nil {
		return out
	}
	for _, d := range h.rows {
		out[normalizePyName(d.Name)] = true
	}
	return out
}

// pyprojectDirect returns the normalized names the pyproject.toml next to a lock file asks for (none without one).
func pyprojectDirect(s *sink, find Finder) map[string]bool {
	pp := find("pyproject.toml", false)
	if pp == nil {
		return nil
	}
	direct, _ := helperParsed(s.ctx, "pyproject.toml", pp, func() (map[string]bool, int64) {
		m := pyprojectDeps(s, pp)
		return m, int64(len(m)) * 96
	})
	return direct
}

// tomlPackage is one [[package]] table (or the [manifest] table) of a TOML lock file, with only the keys its reader
// asked for.
type tomlPackage struct {
	fields map[string]string            // key -> raw value, of the table itself
	tables map[string]map[string]string // [package.<name>] -> key -> raw value
}

// tomlLockSpec names the keys and the subtables of a table that a lock file reader keeps.
type tomlLockSpec struct{ fields, tables []string }

// tomlLockPackages reads the [[package]] tables of a TOML lock file (uv.lock, pdm.lock) with the statement reader,
// so a value that spans lines (an array, a multi-line string) is never read as statements, and the [manifest] table
// if manifest names keys. Only the keys and subtables the specs name are kept; everything else is read and dropped.
// A kept key given twice, as a dotted key or as a table of its own, and a subtable of a kept subtable are parse
// errors: neither tool writes them, and a reader that took the first or the last value could be made to show
// another package than the one installed.
func tomlLockPackages(s *sink, data []byte, name string, pkg, manifest tomlLockSpec) ([]*tomlPackage, *tomlPackage, error) {
	data, err := prepass(data, false)
	if err != nil {
		return nil, nil, err
	}
	newTable := func() *tomlPackage {
		return &tomlPackage{fields: map[string]string{}, tables: map[string]map[string]string{}}
	}
	var pkgs []*tomlPackage
	var man *tomlPackage
	manHeader := false
	var cur *tomlPackage // the [[package]] or [manifest] the headers below belong to
	var spec tomlLockSpec
	var into map[string]string // the table the key = value lines go to, nil for one that isn't kept
	top := false               // into is cur's own table
	r := &tomlReader{s: s, data: data}
	for {
		st, ok, err := r.next()
		if err != nil {
			return nil, nil, scanErr(err, name)
		}
		if !ok {
			return pkgs, man, nil
		}
		k := st.Key
		if st.Header {
			into, top = nil, false
			switch {
			case k[0] == "package":
				spec = pkg
				if len(k) == 1 && st.Array {
					if err := s.entry(); err != nil {
						return nil, nil, err
					}
					cur = newTable()
					pkgs = append(pkgs, cur)
					into, top = cur.fields, true
					continue
				}
				if len(k) == 1 || cur == nil || cur == man {
					return nil, nil, parseErr("%s: package table", name)
				}
			case k[0] == "manifest" && (manifest.fields != nil || manifest.tables != nil):
				spec = manifest
				if man == nil {
					man = newTable()
				}
				cur = man
				if len(k) == 1 {
					if st.Array || manHeader {
						return nil, nil, parseErr("%s: manifest table", name)
					}
					manHeader = true
					into, top = man.fields, true
					continue
				}
			default:
				cur = nil // [metadata], [options], ...
				continue
			}
			switch {
			case slices.Contains(spec.fields, k[1]):
				return nil, nil, parseErr("%s: %s as a table", name, k[1])
			case slices.Contains(spec.tables, k[1]):
				if len(k) > 2 || st.Array || cur.tables[k[1]] != nil {
					return nil, nil, parseErr("%s: %s table", name, k[1])
				}
				into = map[string]string{}
				cur.tables[k[1]] = into
			}
			continue
		}
		switch {
		case into == nil:
			continue
		case top && slices.Contains(spec.tables, k[0]):
			return nil, nil, parseErr("%s: %s as a value", name, k[0])
		case top && !slices.Contains(spec.fields, k[0]):
			continue
		case len(k) > 1:
			return nil, nil, parseErr("%s: dotted key %s", name, k[0])
		}
		if _, dup := into[k[0]]; dup {
			return nil, nil, parseErr("%s: %s given twice", name, k[0])
		}
		if err := s.entry(); err != nil {
			return nil, nil, err
		}
		into[k[0]] = st.Value
	}
}

// pyLockString is a string field of a lock file's package: "" if it is absent, a parse error if it isn't a string.
func pyLockString(p *tomlPackage, key string) (string, error) {
	raw, has := p.fields[key]
	if !has {
		return "", nil
	}
	v, ok := tomlStr(raw)
	if !ok {
		return "", parseErr("lock file: %s is no string", key)
	}
	return v, nil
}

// parseUVLock reads the [[package]] tables of uv.lock. The workspace members are the package whose source is the
// lock's own directory (`editable` or `virtual` "."; the project of a lock without a workspace) and the packages the
// [manifest] members list names with an editable or virtual source: they are no dependencies, their directories are
// the ones the lock covers, and what they depend on (their dependencies, optional-dependencies and dev-dependencies)
// is direct, as are the requirements and dependency-groups of the [manifest] (those of a virtual workspace root,
// which is no package). Any other editable or virtual package (a path dependency outside the workspace) and a
// package from a directory or a file on the disk (`directory`, `path`) is part of the repository, not a dependency,
// as for poetry, and what it depends on is not direct.
func parseUVLock(s *sink, data []byte, _ Finder) error {
	pkgs, man, err := tomlLockPackages(s, data, "uv.lock",
		tomlLockSpec{fields: []string{"name", "version", "source", "dependencies"}, tables: []string{"optional-dependencies", "dev-dependencies"}},
		tomlLockSpec{fields: []string{"members", "requirements"}, tables: []string{"dependency-groups"}})
	if err != nil {
		return err
	}
	s.info.Dirs = []string{"."}
	dirs := map[string]bool{".": true}
	direct := map[string]bool{}
	// addNames marks direct the names of an array of requirements ({ name = "x", ... })
	addNames := func(lists ...string) error {
		for _, raw := range lists {
			if raw == "" {
				continue
			}
			items, err := tomlArray(s, raw)
			if err != nil {
				return err
			}
			for _, item := range items {
				t, ok := tomlTable(s, item)
				if !ok {
					return parseErr("uv.lock: dependency")
				}
				n, ok := tomlStr(t["name"])
				if !ok {
					return parseErr("uv.lock: dependency name")
				}
				direct[normalizePyName(n)] = true
			}
		}
		return nil
	}
	tableLists := func(p *tomlPackage, lists []string) []string {
		for _, t := range p.tables {
			for _, v := range t {
				lists = append(lists, v)
			}
		}
		return lists
	}
	members := map[string]bool{}
	if man != nil {
		if raw, has := man.fields["members"]; has {
			items, err := tomlArray(s, raw)
			if err != nil {
				return err
			}
			for _, item := range items {
				n, ok := tomlStr(item)
				if !ok {
					return parseErr("uv.lock: manifest member")
				}
				members[normalizePyName(n)] = true
			}
		}
		if err := addNames(tableLists(man, []string{man.fields["requirements"]})...); err != nil {
			return err
		}
	}
	var rows []Dependency
	for _, p := range pkgs {
		var d Dependency
		if d.Name, err = pyLockString(p, "name"); err != nil {
			return err
		}
		if d.Version, err = pyLockString(p, "version"); err != nil {
			return err
		}
		source := map[string]string{}
		if raw, has := p.fields["source"]; has {
			var ok bool
			if source, ok = tomlTable(s, raw); !ok {
				return parseErr("uv.lock: source")
			}
		}
		local, member := false, ""
		for _, kind := range []string{"directory", "path", "editable", "virtual"} {
			raw, has := source[kind]
			if !has {
				continue
			}
			dir, ok := tomlStr(raw)
			if !ok {
				return parseErr("uv.lock: source %s", kind)
			}
			local = true
			if kind == "editable" || kind == "virtual" {
				if dir = path.Clean(strings.TrimPrefix(dir, "./")); dir == "." || members[normalizePyName(d.Name)] {
					member = dir
				}
			}
		}
		if member == "" {
			if !local && d.Name != "" {
				rows = append(rows, d)
			}
			continue
		}
		if !dirs[member] && ValidPath(member) && member != ".." && !strings.HasPrefix(member, "../") && !path.IsAbs(member) {
			dirs[member] = true
			s.info.Dirs = append(s.info.Dirs, member)
		}
		if err := addNames(tableLists(p, []string{p.fields["dependencies"]})...); err != nil {
			return err
		}
	}
	for _, d := range rows {
		d.Direct = direct[normalizePyName(d.Name)]
		if err := s.emit(d); err != nil {
			return err
		}
	}
	return nil
}

// parsePDMLock reads the [[package]] tables of pdm.lock. A package from the disk (`path`, or a `file:` URL) is part
// of the repository, not a dependency. The lock file doesn't say what the project asks for, so the direct packages
// come from the pyproject.toml next to it, if there is one.
func parsePDMLock(s *sink, data []byte, find Finder) error {
	direct := pyprojectDirect(s, find)
	pkgs, _, err := tomlLockPackages(s, data, "pdm.lock", tomlLockSpec{fields: []string{"name", "version", "path", "url"}}, tomlLockSpec{})
	if err != nil {
		return err
	}
	for _, p := range pkgs {
		var d Dependency
		if d.Name, err = pyLockString(p, "name"); err != nil {
			return err
		}
		if d.Version, err = pyLockString(p, "version"); err != nil {
			return err
		}
		u, err := pyLockString(p, "url")
		if err != nil {
			return err
		}
		if _, err := pyLockString(p, "path"); err != nil {
			return err
		}
		if _, local := p.fields["path"]; local || strings.HasPrefix(strings.ToLower(u), "file:") || d.Name == "" {
			continue
		}
		d.Direct = direct[normalizePyName(d.Name)]
		if err := s.emit(d); err != nil {
			return err
		}
	}
	return nil
}
