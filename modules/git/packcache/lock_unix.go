// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

//go:build unix

package packcache

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

var errLocked = errors.New("locked by another process")

// Supported reports whether the cache works on this system: it needs flock(2).
const Supported = true

// lockFile takes an flock(2) lock, which the kernel releases when the process dies, so a crashed build leaves no lock.
func lockFile(f *os.File, exclusive, wait bool) error {
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	if !wait {
		how |= syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(f.Fd()), how)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errLocked
		}
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// detach starts the builder in its own session, so that a signal to its starter's process group (a client's cancel)
// doesn't reach it.
func detach(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func killGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

// keepFromChildren sets close-on-exec on inherited descriptors, so that pack-objects doesn't hold the locks.
func keepFromChildren(fds ...int) {
	for _, fd := range fds {
		syscall.CloseOnExec(fd)
	}
}

// allocated is the disk space the file takes: a preallocated build file takes more than its size.
func allocated(fi os.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Blocks * 512
	}
	return fi.Size()
}
