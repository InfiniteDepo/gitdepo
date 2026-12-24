// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package cmd

import (
	"context"
	"os"
	"path/filepath"

	"forgejo.org/cmd/forgejo"
	"forgejo.org/cmd/hook"
	audit_model "forgejo.org/models/audit"
	"forgejo.org/modules/log"
	"forgejo.org/modules/setting"

	"github.com/urfave/cli/v3"
)

func NewMainApp(version, versionExtra string) *cli.Command {
	path, err := os.Executable()
	if err != nil {
		panic(err)
	}
	executable := filepath.Base(path)

	subCmdsStandalone := make([]*cli.Command, 0, 10)
	subCmdWithConfig := make([]*cli.Command, 0, 10)
	globalFlags := func() []cli.Flag { return []cli.Flag{} }

	//
	// If the executable is forgejo-cli, provide a Forgejo specific CLI
	// that is NOT compatible with Gitea.
	//
	if executable == "forgejo-cli" {
		subCmdsStandalone = append(subCmdsStandalone, forgejo.CmdActions(context.Background()))
		globalFlags = func() []cli.Flag {
			return []cli.Flag{
				&cli.BoolFlag{
					Name: "quiet",
				},
				&cli.BoolFlag{
					Name: "verbose",
				},
			}
		}
	} else {
		//
		// Otherwise provide a Gitea compatible CLI which includes Forgejo
		// specific additions under the forgejo-cli subcommand. It allows
		// admins to migration from Gitea to Forgejo by replacing the gitea
		// binary and rename it to forgejo if they want.
		//
		subCmdsStandalone = append(subCmdsStandalone, forgejo.CmdForgejo(context.Background()))
		subCmdWithConfig = append(subCmdWithConfig, cmdActions())
	}

	return innerNewMainApp(version, versionExtra, subCmdsStandalone, subCmdWithConfig, globalFlags)
}

func innerNewMainApp(version, versionExtra string, subCmdsStandaloneArgs, subCmdWithConfigArgs []*cli.Command, globalFlagsArgs func() []cli.Flag) *cli.Command {
	app := &cli.Command{}
	app.Name = "forgejo"
	app.Usage = "Beyond coding. We forge."
	app.Description = `By default, forgejo will start serving using the web-server with no argument, which can alternatively be run by running the subcommand "web".`
	app.Version = version + versionExtra
	app.EnableShellCompletion = true

	// these sub-commands need to use config file
	subCmdWithConfig := []*cli.Command{
		cmdHelp(), // the "help" sub-command was used to show the more information for "work path" and "custom config"
		cmdWeb(),
		cmdServ(),
		cmdGitPod(),
		hook.Command(),
		cmdKeys(),
		cmdDump(),
		cmdAdmin(),
		cmdMigrate(),
		cmdDoctor(),
		cmdManager(),
		cmdEmbedded(),
		cmdMigrateStorage(),
		cmdDumpRepository(),
		cmdRestoreRepository(),
	}

	subCmdWithConfig = append(subCmdWithConfig, subCmdWithConfigArgs...)

	// these sub-commands do not need the config file, and they do not depend on any path or environment variable.
	subCmdStandalone := []*cli.Command{
		cmdCert(),
		cmdGenerate(),
	}
	subCmdStandalone = append(subCmdStandalone, subCmdsStandaloneArgs...)

	app.DefaultCommand = cmdWeb().Name

	globalFlags := func() []cli.Flag {
		return append(appGlobalFlags(), globalFlagsArgs()...)
	}
	app.Flags = append(app.Flags, cli.VersionFlag)
	app.Flags = append(app.Flags, globalFlags()...)
	prepareLogger := PrepareConsoleLoggerLevel(log.INFO)
	app.Before = func(ctx context.Context, c *cli.Command) (context.Context, error) {
		ctx, err := prepareLogger(ctx, c)
		return withCLIActor(ctx, c.Args().First()), err
	}
	for i := range subCmdWithConfig {
		prepareSubcommandWithConfig(subCmdWithConfig[i], globalFlags)
	}
	app.Commands = append(app.Commands, subCmdWithConfig...)
	app.Commands = append(app.Commands, subCmdStandalone...)

	setting.InitEnvVars()
	return app
}

// withCLIActor makes "cli" the audit actor of commands that change data in-process. The servers set their own actors:
// web (also the default command) per request, serv and hook through the internal API.
func withCLIActor(ctx context.Context, subcommand string) context.Context {
	switch subcommand {
	case "", "web", "serv", "hook":
		return ctx
	}
	return audit_model.WithCLI(ctx)
}

func RunMainApp(app *cli.Command, args ...string) error {
	return hook.RunApp(app, args...)
}
