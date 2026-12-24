// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package setting

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"forgejo.org/modules/log"
)

// What the server does when a repository mount lacks the NFS options git needs ([repository] STORAGE_MOUNT_CHECK).
const (
	MountCheckRefuse = "refuse" // stop at start
	MountCheckWarn   = "warn"   // log a warning and start
)

// mountEntry is one line of /proc/self/mountinfo.
type mountEntry struct {
	mountPoint string
	fsType     string
	source     string
	options    map[string]string // the mount's and the file system's options; a flag has the value ""
}

// parseMountInfo reads the format of /proc/<pid>/mountinfo (proc(5)).
func parseMountInfo(r io.Reader) ([]mountEntry, error) {
	var mounts []mountEntry
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		sep := -1
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				sep = i
				break
			}
		}
		if len(fields) < 6 || sep < 0 || len(fields) < sep+3 {
			return nil, fmt.Errorf("malformed mountinfo line %q", line)
		}
		m := mountEntry{
			mountPoint: unescapeMountField(fields[4]),
			fsType:     fields[sep+1],
			source:     unescapeMountField(fields[sep+2]),
			options:    map[string]string{},
		}
		opts := fields[5]
		if len(fields) > sep+3 {
			opts += "," + fields[sep+3]
		}
		for opt := range strings.SplitSeq(opts, ",") {
			key, value, _ := strings.Cut(opt, "=")
			m.options[key] = value
		}
		mounts = append(mounts, m)
	}
	return mounts, scanner.Err()
}

// unescapeMountField decodes the octal escapes (\040 for a space) the kernel writes in paths.
func unescapeMountField(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// isUnder reports whether path is dir or inside it (both clean and absolute).
func isUnder(path, dir string) bool {
	return path == dir || dir == "/" || strings.HasPrefix(path, dir+"/")
}

// mountOf is the mount a path is on: the longest mount point holding it, the later line if one is mounted over
// another.
func mountOf(mounts []mountEntry, path string) *mountEntry {
	var found *mountEntry
	for i := range mounts {
		m := &mounts[i]
		if isUnder(path, m.mountPoint) && (found == nil || len(m.mountPoint) >= len(found.mountPoint)) {
			found = m
		}
	}
	return found
}

// nfsMountProblems lists what an NFS mount lacks for git: a hard mount (a soft one returns errors mid-write and
// leaves corrupt objects and refs), lookup caching of positive results only (a cached "no such file" hides a ref
// or object another instance just wrote) and NFS 4.1 or later (sessions: exactly-once replies, so a retried
// rename or create isn't applied twice). Not NFS: nothing.
func nfsMountProblems(m *mountEntry) []string {
	if m.fsType != "nfs" && m.fsType != "nfs4" {
		return nil
	}
	var problems []string
	_, soft := m.options["soft"]
	_, softerr := m.options["softerr"]
	if _, hard := m.options["hard"]; !hard || soft || softerr {
		problems = append(problems, "hard")
	}
	switch m.options["lookupcache"] {
	case "pos", "positive", "none":
	default:
		problems = append(problems, "lookupcache=positive")
	}
	vers, ok := m.options["vers"]
	if !ok {
		vers = m.options["nfsvers"]
	}
	if !nfsVersionAtLeast41(vers) {
		problems = append(problems, "vers=4.1 or later (mounted with "+cmp.Or(vers, "an unknown version")+")")
	}
	return problems
}

func nfsVersionAtLeast41(vers string) bool {
	majorStr, minorStr, _ := strings.Cut(vers, ".")
	major, err := strconv.Atoi(majorStr)
	if err != nil {
		return false
	}
	minor := 0
	if minorStr != "" {
		if minor, err = strconv.Atoi(minorStr); err != nil {
			return false
		}
	}
	return major > 4 || major == 4 && minor >= 1
}

// repoMountProblems checks the mounts of the given directories (clean, absolute, symlinks resolved) and of every
// mount inside them (a share mounted on its own), once per mount point.
func repoMountProblems(mounts []mountEntry, dirs []string) []string {
	var problems []string
	seen := map[string]bool{}
	check := func(m *mountEntry, what string) {
		if m == nil || seen[m.mountPoint] {
			return
		}
		seen[m.mountPoint] = true
		if missing := nfsMountProblems(m); len(missing) > 0 {
			problems = append(problems, fmt.Sprintf("%s is on NFS (%s at %s) without the options git needs: %s",
				what, m.source, m.mountPoint, strings.Join(missing, ", ")))
		}
	}
	for _, dir := range dirs {
		check(mountOf(mounts, dir), dir)
		for i := range mounts {
			if mounts[i].mountPoint != dir && isUnder(mounts[i].mountPoint, dir) {
				check(mountOf(mounts, mounts[i].mountPoint), mounts[i].mountPoint)
			}
		}
	}
	return problems
}

// resolvedPath is path with symlinks resolved, read from its nearest existing ancestor: the directory may not be
// created yet at the first start.
func resolvedPath(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return filepath.Join(path, rest)
		}
		rest = filepath.Join(filepath.Base(path), rest)
		path = parent
	}
}

// CheckRepoMounts refuses to start when the repository root, the shares root or a mount inside them is on NFS
// without the options git needs (see docs/storage-layout.md); [repository] STORAGE_MOUNT_CHECK = warn only logs it.
// Without /proc/self/mountinfo (not Linux) there is nothing to check.
func CheckRepoMounts() {
	f, err := os.Open("/proc/self/mountinfo")
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var problems []string
	if err == nil {
		var mounts []mountEntry
		mounts, err = parseMountInfo(f)
		f.Close()
		if err == nil {
			problems = repoMountProblems(mounts, []string{resolvedPath(RepoRootPath), resolvedPath(RepoSharesRoot())})
		}
	}
	if err != nil {
		problems = append(problems, fmt.Sprintf("can't read the mounts of the repositories: %v", err))
	}
	if len(problems) == 0 {
		return
	}
	msg := strings.Join(problems, "\n") + "\nMount the repository volumes with hard,lookupcache=positive,vers=4.1 (see docs/storage-layout.md)."
	if RepoStorage.MountCheck == MountCheckWarn {
		log.Warn("%s\n[repository] STORAGE_MOUNT_CHECK = warn: starting anyway.", msg)
		return
	}
	log.Fatal("%s\nTo start anyway, set [repository] STORAGE_MOUNT_CHECK = warn.", msg)
}
