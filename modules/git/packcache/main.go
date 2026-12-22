// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package packcache

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"strconv"
)

// Main is the hook command `hook pack-objects`: args are its flags, `--`, then git's `git pack-objects ...`. self is
// the command that runs it again (the executable and the words before the flags), for the builder. With --build it
// is the builder.
func Main(ctx context.Context, self, args []string, repoID int64) error {
	var opts Options
	var build string
	flags := flag.NewFlagSet("pack-objects", flag.ContinueOnError)
	flags.StringVar(&opts.Dir, "dir", "", "")
	flags.Int64Var(&opts.MaxSize, "max-size", 0, "")
	flags.DurationVar(&opts.MaxAge, "max-age", 0, "")
	flags.StringVar(&opts.Git, "git", "git", "")
	flags.StringVar(&build, "build", "", "")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if opts.Dir == "" {
		return errors.New("missing --dir")
	}
	if build != "" {
		return Build(ctx, opts, build, flags.Args(), os.Stdin, BuildFile())
	}
	opts.Builder = builderCommand(self, opts)
	repoDir, err := os.Getwd() // upload-pack runs pack-objects in the repository
	if err != nil {
		return err
	}
	return Serve(ctx, opts, repoID, repoDir, flags.Args(), os.Stdin, os.Stdout, os.Stderr)
}

// builderCommand runs self (the hook command) as the builder, with opts.
func builderCommand(self []string, opts Options) func(base string, args []string) *exec.Cmd {
	return func(base string, gitArgs []string) *exec.Cmd {
		a := append(append([]string{}, self[1:]...),
			"--dir="+opts.Dir, "--max-size="+strconv.FormatInt(opts.MaxSize, 10), "--max-age="+opts.MaxAge.String(),
			"--git="+opts.Git, "--build="+base, "--")
		return exec.Command(self[0], append(a, gitArgs...)...)
	}
}
