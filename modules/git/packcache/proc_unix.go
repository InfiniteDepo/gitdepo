// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

//go:build unix && !linux

package packcache

import (
	"os"
	"os/exec"
	"syscall"
)

// ownGroup runs pack-objects in its own process group, which killGroup stops with everything it started.
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func freeSpace(string) (int64, bool) { return 0, false }

func preallocate(*os.File, int64) error { return nil }
