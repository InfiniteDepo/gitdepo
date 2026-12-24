// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"

	"github.com/urfave/cli/v3"
)

func repoBackupFlag() *cli.StringFlag {
	return &cli.StringFlag{Name: "repo", Usage: "The repository: owner/name or owner/project/name", Required: true}
}

func subcmdPullExport() *cli.Command {
	return &cli.Command{
		Name:   "pull-export",
		Usage:  "Export the pull requests of a repository as a JSON document (docs/backup-pull-requests-and-purge.md)",
		Before: noDanglingArgs,
		Action: runPullExport,
		Flags: []cli.Flag{
			repoBackupFlag(),
			&cli.StringFlag{Name: "output", Aliases: []string{"o"}, Usage: "The file to write, - for standard output", Value: "-"},
		},
	}
}

func subcmdPullImport() *cli.Command {
	return &cli.Command{
		Name: "pull-import",
		Usage: "Restore the pull requests of an export into a restored repository, with their numbers; numbers the " +
			"repository already uses are skipped",
		Before: noDanglingArgs,
		Action: runPullImport,
		Flags: []cli.Flag{
			repoBackupFlag(),
			&cli.StringFlag{Name: "input", Aliases: []string{"i"}, Usage: "The export to read, - for standard input", Required: true},
		},
	}
}

func subcmdSecretPurge() *cli.Command {
	return &cli.Command{
		Name: "secret-purge",
		Usage: "Remove objects that were rewritten out of a repository's history from its reflogs, trial-merge refs and " +
			"packs, and report the snapshots and export chains that may still hold them. Only reports unless --run is given",
		Before: noDanglingArgs,
		Action: runSecretPurge,
		Flags: []cli.Flag{
			repoBackupFlag(),
			&cli.StringSliceFlag{Name: "object", Usage: "A commit or blob ID to remove (repeat the flag for several)"},
			&cli.StringFlag{Name: "objects-file", Usage: "A file with one object ID per line"},
			&cli.BoolFlag{Name: "run", Usage: "Purge: without it the command only reports what it would do"},
			&cli.BoolFlag{Name: "drop-export-chains", Usage: "Also drop the repository's export chains (with --run)"},
		},
	}
}

// printRepoBackup writes the JSON answer of the server, or returns its error.
func printRepoBackup(w io.Writer, text string, extra private.ResponseExtra) error {
	if extra.HasError() {
		return errors.New(extra.UserMsg)
	}
	_, err := fmt.Fprintln(w, strings.TrimSpace(text))
	return err
}

func runPullExport(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	setting.MustInstalled()
	text, extra := private.PullExport(ctx, c.String("repo"))
	if extra.HasError() {
		return errors.New(extra.UserMsg)
	}
	if path := c.String("output"); path != "-" {
		return os.WriteFile(path, []byte(text), 0o600)
	}
	return printRepoBackup(c.Root().Writer, text, extra)
}

func runPullImport(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	setting.MustInstalled()
	var doc []byte
	var err error
	if path := c.String("input"); path == "-" {
		doc, err = io.ReadAll(c.Root().Reader)
	} else {
		doc, err = os.ReadFile(path)
	}
	if err != nil {
		return err
	}
	text, extra := private.PullImport(ctx, c.String("repo"), doc)
	return printRepoBackup(c.Root().Writer, text, extra)
}

func runSecretPurge(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	setting.MustInstalled()
	objects := c.StringSlice("object")
	if path := c.String("objects-file"); path != "" {
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		objects = append(objects, strings.Fields(string(content))...)
	}
	text, extra := private.SecretPurge(ctx, private.SecretPurgeParams{
		Repo: c.String("repo"), Objects: objects, Run: c.Bool("run"), DropExportChains: c.Bool("drop-export-chains"),
	})
	return printRepoBackup(c.Root().Writer, text, extra)
}
