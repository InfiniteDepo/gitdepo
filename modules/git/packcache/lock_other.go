// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !unix

package packcache

import (
	"errors"
	"os"
	"os/exec"
)

var errLocked = errors.New("locked by another process")

// Supported reports whether the cache works on this system: it needs flock(2).
const Supported = false

func lockFile(*os.File, bool, bool) error {
	return errors.ErrUnsupported
}

func detach(*exec.Cmd)                  {}
func ownGroup(*exec.Cmd)                {}
func freeSpace(string) (int64, bool)    { return 0, false }
func killGroup(cmd *exec.Cmd)           { _ = cmd.Process.Kill() }
func keepFromChildren(...int)           {}
func preallocate(*os.File, int64) error { return nil }
func allocated(fi os.FileInfo) int64    { return fi.Size() }
