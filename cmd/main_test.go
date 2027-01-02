// Copyright 2022 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/unittest"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/test"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

// testAppEnv makes the test binary the real program: git runs it as the hook binary, and tests as a process of its own.
const testAppEnv = "GITDEPO_TEST_APP"

func TestMain(m *testing.M) {
	if os.Getenv(blobSSHEnv) != "" {
		os.Exit(blobSSH(os.Args))
	}
	if os.Getenv(testAppEnv) != "" {
		if err := RunMainApp(NewMainApp("dev", ""), os.Args...); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	unittest.MainTest(m)
}

func makePathOutput(workPath, customPath, customConf string) string {
	return fmt.Sprintf("WorkPath=%s\nCustomPath=%s\nCustomConf=%s", workPath, customPath, customConf)
}

func newTestApp(testCmdAction func(_ context.Context, ctx *cli.Command) error) *cli.Command {
	app := NewMainApp("version", "version-extra")
	testCmd := &cli.Command{Name: "test-cmd", Action: testCmdAction}
	prepareSubcommandWithConfig(testCmd, appGlobalFlags)
	app.Commands = append(app.Commands, testCmd)
	app.DefaultCommand = testCmd.Name
	return app
}

type runResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

func runTestApp(app *cli.Command, args ...string) (runResult, error) {
	outBuf := new(strings.Builder)
	errBuf := new(strings.Builder)
	app.Writer = outBuf
	app.ErrWriter = errBuf
	exitCode := -1
	// the app loads the config into these, restore them so later tests keep the baseline of unittest.MainTest
	for _, reset := range []func(){
		test.MockProtect(&setting.Actions),
		test.MockProtect(&setting.AppDataPath),
		test.MockProtect(&setting.AppURL),
		test.MockProtect(&setting.Attachment),
		test.MockProtect(&setting.Avatar),
		test.MockProtect(&setting.Badges),
		test.MockProtect(&setting.FundingProviders),
		test.MockProtect(&setting.Git),
		test.MockProtect(&setting.InstallLock),
		test.MockProtect(&setting.LFS),
		test.MockProtect(&setting.Log),
		test.MockProtect(&setting.OAuth2),
		test.MockProtect(&setting.Packages),
		test.MockProtect(&setting.PasswordHashAlgo),
		test.MockProtect(&setting.PprofDataPath),
		test.MockProtect(&setting.RateLimit),
		test.MockProtect(&setting.RepoArchive),
		test.MockProtect(&setting.RepoAvatar),
		test.MockProtect(&setting.RepoRootPath),
		test.MockProtect(&setting.RunUser),
		test.MockProtect(&setting.SSH),
	} {
		defer reset()
	}
	defer test.MockVariableValue(&cli.ErrWriter, app.ErrWriter)()
	defer test.MockVariableValue(&cli.OsExiter, func(code int) {
		if exitCode == -1 {
			exitCode = code // save the exit code once and then reset the writer (to simulate the exit)
			app.Writer, app.ErrWriter, cli.ErrWriter = io.Discard, io.Discard, io.Discard
		}
	})()
	err := RunMainApp(app, args...)
	return runResult{outBuf.String(), errBuf.String(), exitCode}, err
}

func TestCliCmd(t *testing.T) {
	path, err := os.Executable()
	if err != nil {
		panic(err)
	}

	defaultWorkPath := filepath.Dir(path)
	defaultCustomPath := filepath.Join(defaultWorkPath, "custom")
	defaultCustomConf := filepath.Join(defaultCustomPath, "conf/app.ini")

	cli.CommandHelpTemplate = "(command help template)"
	cli.SubcommandHelpTemplate = "(subcommand help template)"

	cases := []struct {
		env map[string]string
		cmd string
		exp string
	}{
		// main command help
		{
			cmd: "./gitea help",
			exp: "DEFAULT CONFIGURATION:",
		},

		// parse paths
		{
			cmd: "./gitea test-cmd",
			exp: makePathOutput(defaultWorkPath, defaultCustomPath, defaultCustomConf),
		},
		{
			cmd: "./gitea -c /tmp/app.ini test-cmd",
			exp: makePathOutput(defaultWorkPath, defaultCustomPath, "/tmp/app.ini"),
		},
		{
			cmd: "./gitea test-cmd -c /tmp/app.ini",
			exp: makePathOutput(defaultWorkPath, defaultCustomPath, "/tmp/app.ini"),
		},
		{
			env: map[string]string{"GITEA_WORK_DIR": "/tmp"},
			cmd: "./gitea test-cmd",
			exp: makePathOutput("/tmp", "/tmp/custom", "/tmp/custom/conf/app.ini"),
		},
		{
			env: map[string]string{"GITEA_WORK_DIR": "/tmp"},
			cmd: "./gitea test-cmd --work-path /tmp/other",
			exp: makePathOutput("/tmp/other", "/tmp/other/custom", "/tmp/other/custom/conf/app.ini"),
		},
		{
			env: map[string]string{"GITEA_WORK_DIR": "/tmp"},
			cmd: "./gitea test-cmd --config /tmp/app-other.ini",
			exp: makePathOutput("/tmp", "/tmp/custom", "/tmp/app-other.ini"),
		},
		{
			env: map[string]string{"GITEA_WORK_DIR": "/tmp"},
			cmd: "./gitea forgejo-cli --help",
			exp: "(subcommand help template)",
		},
	}

	for _, c := range cases {
		t.Run(c.cmd, func(t *testing.T) {
			defer test.MockProtect(&setting.AppWorkPath)()
			defer test.MockProtect(&setting.CustomPath)()
			defer test.MockProtect(&setting.CustomConf)()

			app := newTestApp(func(_ context.Context, ctx *cli.Command) error {
				_, _ = fmt.Fprint(ctx.Root().Writer, makePathOutput(setting.AppWorkPath, setting.CustomPath, setting.CustomConf))
				return nil
			})

			for k, v := range c.env {
				t.Setenv(k, v)
			}
			args := strings.Split(c.cmd, " ") // for test only, "split" is good enough
			r, err := runTestApp(app, args...)
			require.NoError(t, err, c.cmd)
			assert.NotEmpty(t, c.exp, c.cmd)
			assert.Contains(t, r.Stdout, c.exp, c.cmd+"\n"+r.Stdout)
		})
	}
}

func TestCliCmdError(t *testing.T) {
	app := newTestApp(func(_ context.Context, ctx *cli.Command) error { return errors.New("normal error") })
	r, err := runTestApp(app, "./gitea", "test-cmd")
	require.Error(t, err)
	assert.Equal(t, 1, r.ExitCode)
	assert.Empty(t, r.Stdout)
	assert.Equal(t, "Command error: normal error\n", r.Stderr)

	app = newTestApp(func(_ context.Context, ctx *cli.Command) error { return cli.Exit("exit error", 2) })
	r, err = runTestApp(app, "./gitea", "test-cmd")
	require.Error(t, err)
	assert.Equal(t, 2, r.ExitCode)
	assert.Empty(t, r.Stdout)
	assert.Equal(t, "exit error\n", r.Stderr)

	app = newTestApp(func(_ context.Context, ctx *cli.Command) error { return nil })
	r, err = runTestApp(app, "./gitea", "test-cmd", "--no-such")
	require.Error(t, err)
	assert.Equal(t, 1, r.ExitCode)
	assert.Equal(t, "Incorrect Usage: flag provided but not defined: -no-such\n\n", r.Stderr)
	assert.Empty(t, r.Stdout)

	app = newTestApp(func(_ context.Context, ctx *cli.Command) error { return nil })
	r, err = runTestApp(app, "./gitea", "test-cmd")
	require.NoError(t, err)
	assert.Equal(t, -1, r.ExitCode) // the cli.OsExiter is not called
	assert.Empty(t, r.Stdout)
	assert.Empty(t, r.Stderr)
}

func TestWithCLIActor(t *testing.T) {
	for _, server := range []string{"", "web", "serv", "hook"} {
		assert.Nil(t, audit_model.ActorFromContext(withCLIActor(t.Context(), server)), server)
	}
	assert.Equal(t, audit_model.ActorCLI, audit_model.ActorFromContext(withCLIActor(t.Context(), "admin")).Type)
}
