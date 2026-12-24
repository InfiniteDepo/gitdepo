// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"fmt"

	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"

	"github.com/urfave/cli/v3"
)

func subcmdBitbucketMergeUser() *cli.Command {
	return &cli.Command{
		Name:  "bitbucket-merge-user",
		Usage: "Merge a disabled placeholder user of a Bitbucket import into the person's account",
		Description: "Gives --into (an ordinary account: no site admin, not restricted) the authorship of the pull requests, comments, reviews, tasks, reactions and releases the " +
			"placeholder stands for in the repositories imported from Bitbucket, and maps its Bitbucket user to --into " +
			"for later imports. The placeholder stays disabled; delete it afterwards. Recorded in the audit log.",
		Before: noDanglingArgs,
		Action: runBitbucketMergeUser,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "placeholder", Usage: "Name of the placeholder user", Required: true},
			&cli.StringFlag{Name: "into", Usage: "Name of the account it is merged into", Required: true},
		},
	}
}

func runBitbucketMergeUser(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	setting.MustInstalled()
	text, extra := private.BitbucketMergeUser(ctx, private.BitbucketMergeUserParams{Placeholder: c.String("placeholder"), Into: c.String("into")})
	if extra.HasError() {
		return handleCliResponseExtra(extra)
	}
	_, err := fmt.Fprintln(c.Root().Writer, text)
	return err
}
