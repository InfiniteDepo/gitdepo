// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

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
					&cli.BoolFlag{Name: "force", Usage: "Replace the --output file if it exists"},
				},
			},
		},
	}
}

func runConvertDevSensei(_ context.Context, c *cli.Command) error {
	if c.Args().Len() != 1 {
		return errors.New("name one devsensei.yaml")
	}
	in, err := os.Open(c.Args().First())
	if err != nil {
		return err
	}
	defer in.Close()
	content, err := io.ReadAll(io.LimitReader(in, git_model.MaxRulesFileSize+1)) // the converter refuses a longer one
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
	name := c.String("output")
	if name == "" {
		_, err = c.Root().Writer.Write(out)
		return err
	}
	if _, err := os.Lstat(name); err == nil && !c.Bool("force") {
		return fmt.Errorf("%s exists: use --force to replace it", name)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// a temporary file renamed into place, so a failed write never leaves half a rules file
	tmp, err := os.CreateTemp(filepath.Dir(name), ".rules-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), name)
}
