// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	git_model "forgejo.org/models/git"

	"github.com/urfave/cli/v3"
)

func subcmdRules() *cli.Command {
	return &cli.Command{
		Name:  "rules",
		Usage: "Work with rules files (" + git_model.RulesFilePath + ")",
		Commands: []*cli.Command{
			{
				Name:      "convert-devsensei",
				Usage:     "Convert a devsensei.yaml into a rules file",
				ArgsUsage: "<devsensei.yaml>",
				Description: "Writes the rules file to --output, or to stdout. Every part of the devsensei.yaml the rules " +
					"file can't express exactly is listed on stderr and as comments in the result. Runs offline: " +
					"e-mail addresses aren't resolved to users (the Bitbucket importer resolves them).",
				Action: runConvertDevSensei,
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "output", Aliases: []string{"o"}, Usage: "File to write the rules file to"},
				},
			},
		},
	}
}

func runConvertDevSensei(_ context.Context, c *cli.Command) error {
	if c.Args().Len() != 1 {
		return errors.New("name one devsensei.yaml")
	}
	content, err := os.ReadFile(c.Args().First())
	if err != nil {
		return err
	}
	out, notes, err := git_model.ConvertDevSensei(content, nil)
	for _, n := range notes {
		fmt.Fprintln(c.Root().ErrWriter, n.String())
	}
	if err != nil {
		return err
	}
	if name := c.String("output"); name != "" {
		return os.WriteFile(name, out, 0o644)
	}
	_, err = c.Root().Writer.Write(out)
	return err
}
