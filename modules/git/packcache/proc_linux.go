// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package packcache

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// ownGroup runs pack-objects in its own process group, which killGroup stops with everything it started, and kills
// it when the builder dies (the thread that started it ends).
func ownGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}

func freeSpace(dir string) (int64, bool) {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0, false
	}
	return int64(st.Bavail) * st.Bsize, true
}

// preallocate reserves size bytes for the build file without changing its size (readers go by the size), so a full
// disk refuses the build before any byte is sent. File systems without fallocate(2) are left to the write errors.
func preallocate(f *os.File, size int64) error {
	if size <= 0 {
		return nil
	}
	const keepSize = 0x01 // FALLOC_FL_KEEP_SIZE
	err := syscall.Fallocate(int(f.Fd()), keepSize, 0, size)
	if errors.Is(err, syscall.ENOSPC) {
		return errNoSpace
	}
	return nil
}
