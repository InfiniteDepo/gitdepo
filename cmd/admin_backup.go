// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"errors"
	"fmt"

	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"

	"github.com/urfave/cli/v3"
)

func subcmdBackup() *cli.Command {
	return &cli.Command{
		Name:  "backup",
		Usage: "Backup notification channels",
		Commands: []*cli.Command{{
			Name:   "notify-test",
			Usage:  "Send a test notification to a backup notification channel and show the outcome",
			Before: noDanglingArgs,
			Action: runBackupNotifyTest,
			Flags: []cli.Flag{
				&cli.StringFlag{Name: "channel", Usage: "Name of the channel", Required: true},
				&cli.StringFlag{Name: "org", Usage: "Organization of the channel; an instance channel if not set"},
			},
		}},
	}
}

func runBackupNotifyTest(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	setting.MustInstalled()
	text, extra := private.BackupNotifyTest(ctx, c.String("org"), c.String("channel"))
	if extra.HasError() {
		return errors.New(extra.UserMsg)
	}
	_, err := fmt.Fprintln(c.Root().Writer, text)
	return err
}
