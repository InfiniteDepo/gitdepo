// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package util

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// CreateFileExclusive creates file with data unless it exists, and reports whether it did. The data is written to
// a temporary file in the same directory, synced and closed before a hard link gives it its name, so the file never
// exists half written: not while it is being written, not after a crash, and not to another instance on a shared
// file system that creates the same file at the same time (one link wins, the others find the winner's file).
func CreateFileExclusive(file string, data []byte, perm os.FileMode) (created bool, err error) {
	tmp, err := os.CreateTemp(filepath.Dir(file), ".tmp-"+filepath.Base(file)+"-*")
	if err != nil {
		return false, err
	}
	defer func() { _ = Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	if err := os.Link(tmp.Name(), file); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
