// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package hook

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	"forgejo.org/modules/optional"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"
	"forgejo.org/tests/internaltest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

// Capture what's being written into a standard file descriptor.
func captureOutput(t *testing.T, stdFD *os.File) (finish func() (output string)) {
	t.Helper()

	r, w, err := os.Pipe()
	require.NoError(t, err)
	resetStdout := test.MockVariableValue(stdFD, *w)

	return func() (output string) {
		w.Close()
		resetStdout()

		out, err := io.ReadAll(r)
		require.NoError(t, err)
		return string(out)
	}
}

func TestPktLine(t *testing.T) {
	ctx := t.Context()

	t.Run("Read", func(t *testing.T) {
		s := strings.NewReader("0000")
		r := bufio.NewReader(s)
		result, err := readPktLine(ctx, r, pktLineTypeFlush)
		require.NoError(t, err)
		assert.Equal(t, pktLineTypeFlush, result.Type)

		s = strings.NewReader("0006a\n")
		r = bufio.NewReader(s)
		result, err = readPktLine(ctx, r, pktLineTypeData)
		require.NoError(t, err)
		assert.Equal(t, pktLineTypeData, result.Type)
		assert.Equal(t, []byte("a\n"), result.Data)

		s = strings.NewReader("0004")
		r = bufio.NewReader(s)
		result, err = readPktLine(ctx, r, pktLineTypeData)
		require.Error(t, err)
		assert.Nil(t, result)

		data := strings.Repeat("x", 65516)
		r = bufio.NewReader(strings.NewReader("fff0" + data))
		result, err = readPktLine(ctx, r, pktLineTypeData)
		require.NoError(t, err)
		assert.Equal(t, pktLineTypeData, result.Type)
		assert.Equal(t, []byte(data), result.Data)

		r = bufio.NewReader(strings.NewReader("fff1a"))
		result, err = readPktLine(ctx, r, pktLineTypeData)
		require.Error(t, err)
		assert.Nil(t, result)
	})

	t.Run("Write", func(t *testing.T) {
		w := bytes.NewBuffer([]byte{})
		err := writeFlushPktLine(ctx, w)
		require.NoError(t, err)
		assert.Equal(t, []byte("0000"), w.Bytes())

		w.Reset()
		err = writeDataPktLine(ctx, w, []byte("a\nb"))
		require.NoError(t, err)
		assert.Equal(t, []byte("0007a\nb"), w.Bytes())

		w.Reset()
		data := bytes.Repeat([]byte{0x05}, 288)
		err = writeDataPktLine(ctx, w, data)
		require.NoError(t, err)
		assert.Equal(t, append([]byte("0124"), data...), w.Bytes())

		w.Reset()
		err = writeDataPktLine(ctx, w, nil)
		require.Error(t, err)
		assert.Empty(t, w.Bytes())

		w.Reset()
		data = bytes.Repeat([]byte{0x64}, 65516)
		err = writeDataPktLine(ctx, w, data)
		require.NoError(t, err)
		assert.Equal(t, append([]byte("fff0"), data...), w.Bytes())

		w.Reset()
		err = writeDataPktLine(ctx, w, bytes.Repeat([]byte{0x64}, 65516+1))
		require.Error(t, err)
		assert.Empty(t, w.Bytes())
	})
}

func TestDelayWriter(t *testing.T) {
	// Setup the environment.
	defer test.MockVariableValue(&setting.InstallLock, true)()
	defer test.MockVariableValue(&setting.Git.VerbosePush, true)()
	t.Setenv("SSH_ORIGINAL_COMMAND", "true")
	t.Setenv(private.EnvRepoID, "1")

	// Setup the Stdin.
	f, err := os.OpenFile(t.TempDir()+"/stdin", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
	require.NoError(t, err)
	_, err = f.Write([]byte("00000000000000000000 00000000000000000001 refs/head/main\n"))
	require.NoError(t, err)
	_, err = f.Seek(0, 0)
	require.NoError(t, err)
	defer test.MockVariableValue(os.Stdin, *f)()

	// Setup the server that processes the hooks.
	defer test.MockVariableValue(&setting.InternalListenerPath, "random")()
	internaltest.NewInternalTestServer(t, optional.Some(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Millisecond * 600)
		_, _ = w.Write([]byte("ok"))
	})))

	app := cli.Command{}
	app.Commands = []*cli.Command{subcmdHookPreReceive()}

	t.Run("Should delay", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Git.VerbosePushDelay, time.Millisecond*500)()
		finish := captureOutput(t, os.Stdout)

		err = app.Run(t.Context(), []string{"./forgejo", "pre-receive"})
		require.NoError(t, err)
		out := finish()

		require.Contains(t, out, "* Checking 1 references")
		require.Contains(t, out, "Checked 1 references in total")
	})

	t.Run("Shouldn't delay", func(t *testing.T) {
		defer test.MockVariableValue(&setting.Git.VerbosePushDelay, time.Second*5)()
		finish := captureOutput(t, os.Stdout)

		err = app.Run(t.Context(), []string{"./forgejo", "pre-receive"})
		require.NoError(t, err)
		out := finish()

		require.NoError(t, err)
		require.Empty(t, out)
	})
}

func TestRunHookPrePostReceive(t *testing.T) {
	// Setup the environment.
	defer test.MockVariableValue(&setting.InstallLock, true)()
	defer test.MockVariableValue(&setting.Git.VerbosePush, true)()
	defer test.MockVariableValue(&setting.InternalListenerPath, "random")()
	t.Setenv("SSH_ORIGINAL_COMMAND", "true")
	t.Setenv(private.EnvRepoID, "42")

	tests := []struct {
		name        string
		inputLine   string
		oldCommitID string
		newCommitID string
		refFullName string
	}{
		{
			name:        "base case",
			inputLine:   "00000000000000000000 00000000000000000001 refs/head/main\n",
			oldCommitID: "00000000000000000000",
			newCommitID: "00000000000000000001",
			refFullName: "refs/head/main",
		},
		{
			name:        "nbsp case",
			inputLine:   "00000000000000000000 00000000000000000001 refs/head/ma\u00A0in\n",
			oldCommitID: "00000000000000000000",
			newCommitID: "00000000000000000001",
			refFullName: "refs/head/ma\u00A0in",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup the Stdin.
			f, err := os.OpenFile(t.TempDir()+"/stdin", os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o666)
			require.NoError(t, err)
			_, err = f.Write([]byte(tt.inputLine))
			require.NoError(t, err)
			_, err = f.Seek(0, 0)
			require.NoError(t, err)
			defer test.MockVariableValue(os.Stdin, *f)()

			// Setup the server that processes the hooks.
			var serverError error
			var hookOpts *private.HookOptions
			var hookPath string

			internaltest.NewInternalTestServer(t, optional.Some(
				http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hookPath = r.URL.Path
					body, err := io.ReadAll(r.Body)
					if err != nil {
						serverError = err
						w.WriteHeader(500)
						return
					}

					err = json.Unmarshal(body, &hookOpts)
					if err != nil {
						serverError = err
						w.WriteHeader(500)
						return
					}

					w.WriteHeader(200)
					if strings.Contains(r.URL.Path, "/pre-receive/") {
						_, serverError = w.Write([]byte("ok"))
						return
					}

					resp := &private.HookPostReceiveResult{}
					bytes, err := json.Marshal(resp)
					if err != nil {
						serverError = err
						return
					}

					_, err = w.Write(bytes)
					if err != nil {
						serverError = err
						return
					}
				}),
			))

			t.Run("pre-receive", func(t *testing.T) {
				app := cli.Command{}
				app.Commands = []*cli.Command{subcmdHookPreReceive()}

				finish := captureOutput(t, os.Stdout)
				err = app.Run(t.Context(), []string{"./forgejo", "pre-receive"})
				require.NoError(t, err)
				out := finish()
				require.Empty(t, out)

				require.NoError(t, serverError)
				require.NotNil(t, hookOpts)
				assert.Equal(t, "/api/internal/hook/pre-receive/42", hookPath, "the repository is named by its ID")

				require.Len(t, hookOpts.OldCommitIDs, 1)
				assert.Equal(t, tt.oldCommitID, hookOpts.OldCommitIDs[0])
				require.Len(t, hookOpts.NewCommitIDs, 1)
				assert.Equal(t, tt.newCommitID, hookOpts.NewCommitIDs[0])
				require.Len(t, hookOpts.RefFullNames, 1)
				assert.Equal(t, git.RefName(tt.refFullName), hookOpts.RefFullNames[0])
			})

			// seek stdin back to beginning
			_, err = f.Seek(0, 0)
			require.NoError(t, err)
			// reset state from prev test
			serverError = nil
			hookOpts = nil

			t.Run("post-receive", func(t *testing.T) {
				app := cli.Command{}
				app.Commands = []*cli.Command{subcmdHookPostReceive()}

				finish := captureOutput(t, os.Stdout)
				err = app.Run(t.Context(), []string{"./forgejo", "post-receive"})
				require.NoError(t, err)
				out := finish()
				require.Empty(t, out)

				require.NoError(t, serverError)
				require.NotNil(t, hookOpts)
				assert.Equal(t, "/api/internal/hook/post-receive/42", hookPath, "the repository is named by its ID")

				require.Len(t, hookOpts.OldCommitIDs, 1)
				assert.Equal(t, tt.oldCommitID, hookOpts.OldCommitIDs[0])
				require.Len(t, hookOpts.NewCommitIDs, 1)
				assert.Equal(t, tt.newCommitID, hookOpts.NewCommitIDs[0])
				require.Len(t, hookOpts.RefFullNames, 1)
				assert.Equal(t, git.RefName(tt.refFullName), hookOpts.RefFullNames[0])
			})
		})
	}
}

// a hook never looks the repository up by its name: without GITEA_REPO_ID the push is refused
func TestRunHookWithoutRepoID(t *testing.T) {
	defer test.MockVariableValue(&setting.InstallLock, true)()
	defer test.MockVariableValue(&setting.InternalListenerPath, "random")()
	t.Setenv("SSH_ORIGINAL_COMMAND", "true")
	t.Setenv(private.EnvRepoUsername, "user2")
	t.Setenv(private.EnvRepoName, "repo1")
	// post-receive runs `git update-server-info` first
	dir := t.TempDir()
	require.NoError(t, exec.Command("git", "init", "--bare", dir).Run())
	t.Chdir(dir)
	called := false
	internaltest.NewInternalTestServer(t, optional.Some(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	})))

	for _, repoID := range []string{"", "0", "-1", "x"} {
		t.Setenv(private.EnvRepoID, repoID)
		for _, cmd := range []*cli.Command{subcmdHookPreReceive(), subcmdHookPostReceive(), subcmdHookProcReceive()} {
			app := cli.Command{Commands: []*cli.Command{cmd}, ExitErrHandler: func(context.Context, *cli.Command, error) {}}
			finish := captureOutput(t, os.Stderr)
			err := app.Run(t.Context(), []string{"./forgejo", cmd.Name})
			require.Error(t, err)
			assert.Contains(t, finish(), "missing repository ID", "%s %q", cmd.Name, repoID)
		}
	}
	assert.False(t, called)
}

// stdout of `hook pack-objects` is the pack: its logger and its errors go to stderr, and it loads no config, whose
// failures (a relative GITEA_WORK_DIR, say) would otherwise be logged to stdout before the command runs.
func TestPackObjectsHookWritesOnlyThePackToStdout(t *testing.T) {
	t.Setenv("GITEA_WORK_DIR", "relative/work")
	app := NewApp("1.0")
	app.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	stdout := captureOutput(t, os.Stdout)
	stderr := captureOutput(t, os.Stderr)
	err := app.Run(t.Context(), []string{"gitdepo-hook", "hook", "pack-objects", "--", "git", "pack-objects"}) // no --dir
	errOut := stderr()
	require.Error(t, err)
	assert.Empty(t, stdout())
	assert.Contains(t, errOut, "missing --dir")

	writer, ok := log.GetManager().GetLogger(log.DEFAULT).DumpWriters()["console-default"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, map[string]any{"Stderr": true}, writer["WriterOption"])
}

func TestReportPackObjectsError(t *testing.T) {
	exitErr := exec.Command("false").Run()
	require.Error(t, exitErr)
	var out bytes.Buffer
	reportPackObjectsError(&out, exitErr)
	assert.Empty(t, out.String(), "pack-objects wrote its own error")

	reportPackObjectsError(&out, errors.Join(errors.New("abandoned"), syscall.ENOSPC, exitErr))
	assert.Contains(t, out.String(), "no space left on device")
}
