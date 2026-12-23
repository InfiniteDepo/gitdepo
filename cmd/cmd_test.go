// Copyright 2026 The Forgejo Authors. All rights reserved.
// SPDX-License-Identifier: MIT
package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// installSignalEnv names the signal a child test process sends to itself.
const installSignalEnv = "FORGEJO_TEST_INSTALL_SIGNAL"

func Test_installSignals(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skipf("Windows does not terminate in an awaitable manner")
		return
	}

	if sig := os.Getenv(installSignalEnv); sig != "" {
		n, err := strconv.Atoi(sig)
		require.NoError(t, err)

		// Register the signal handler. context.Background() is chosen deliberately,
		// because unlike t.Context(), we can be sure that it's not cancelled by a
		// different handler.
		ctx, cancel := installSignals(context.Background())
		t.Cleanup(cancel)

		// Send the signal in the background.
		go syscall.Kill(syscall.Getpid(), syscall.Signal(n))

		select {
		case <-time.Tick(time.Second * 10):
			t.Fatalf("Context not cancelled via signal after 10 seconds")
		case <-ctx.Done():
			t.Logf("Context was cancelled")
		}
		return
	}

	// A signal reaches the whole process, so it also shuts down the process-wide graceful manager
	// while later tests reload the settings it reads. Send each one in a child process.
	for _, s := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(fmt.Sprintf("Context is terminated on %s", s), func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^Test_installSignals$", "-test.v")
			cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d", installSignalEnv, int(s)))
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			require.Contains(t, string(out), "Context was cancelled")
		})
	}
}
