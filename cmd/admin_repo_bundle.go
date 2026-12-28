// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"errors"
	"fmt"
	"time"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"

	"github.com/urfave/cli/v3"
)

func subcmdRepoBundle() *cli.Command {
	return &cli.Command{
		Name:  "repo-bundle",
		Usage: "List and restore the backup bundles of a repository ([backups] in app.ini)",
		Commands: []*cli.Command{{
			Name:   "list",
			Usage:  "List the bundles of a repository, oldest first",
			Before: noDanglingArgs,
			Action: runRepoBundleList,
			Flags: []cli.Flag{
				&cli.Int64Flag{Name: "repo-id", Usage: "The ID of the repository the bundles are of (it may be deleted)", Required: true},
			},
		}, {
			Name: "restore",
			Usage: "Restore the branches and tags of a repository from its bundles, into a new repository or an empty one. " +
				"Every bundle of the chain is checked first (checksum and git bundle verify). LFS objects, the wiki, " +
				"issues and pull requests are not in the bundles",
			Before: noDanglingArgs,
			Action: runRepoBundleRestore,
			Flags: []cli.Flag{
				&cli.Int64Flag{Name: "repo-id", Usage: "The ID of the repository the bundles are of (it may be deleted)", Required: true},
				&cli.Int64Flag{Name: "bundle", Usage: "Restore to this bundle"},
				&cli.StringFlag{Name: "at", Usage: "Restore to the newest bundle written at or before this time: RFC 3339, or YYYY-MM-DD for the end of that day (UTC)"},
				&cli.StringFlag{Name: "owner", Usage: "Owner of the target repository", Required: true},
				&cli.StringFlag{Name: "name", Usage: "Name of the target repository, created if missing", Required: true},
				&cli.StringFlag{Name: "doer", Usage: "Site administrator the restore runs as", Required: true},
				&cli.BoolFlag{Name: "force", Usage: "Replace the branches and tags of a target that has some"},
			},
		}, {
			Name: "restore-project",
			Usage: "Restore every repository of a project from its bundles, deleted ones too. Each goes back into its " +
				"current project: an existing repository only if it is still in the project (one that moved is never " +
				"moved back), a deleted one into the project, or into --target-project when the project is gone",
			Before: noDanglingArgs,
			Action: runRepoBundleRestoreProject,
			Flags: []cli.Flag{
				&cli.Int64Flag{Name: "project-id", Usage: "The ID of the project (it may be deleted)", Required: true},
				&cli.StringFlag{Name: "at", Usage: "Restore each repository to its newest bundle written at or before this time: RFC 3339, or YYYY-MM-DD for the end of that day (UTC)"},
				&cli.Int64Flag{Name: "target-project", Usage: "The ID of the project deleted repositories are created in when their project is gone or not recorded"},
				&cli.StringFlag{Name: "doer", Usage: "Site administrator the restore runs as", Required: true},
				&cli.BoolFlag{Name: "force", Usage: "Replace the branches and tags of existing repositories that have some"},
				&cli.BoolFlag{Name: "dry-run", Usage: "Show what the restore would do, change nothing"},
			},
		}},
	}
}

func runRepoBundleList(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	if err := initDB(ctx); err != nil {
		return err
	}
	bundles, err := repo_model.FindRepoBundles(ctx, c.Int64("repo-id"))
	if err != nil {
		return err
	}
	for _, b := range bundles {
		kind := "full"
		if !b.IsFull() {
			kind = fmt.Sprintf("incremental of %d", b.FullID)
		}
		if _, err := fmt.Fprintf(c.Root().Writer, "bundle %d: %s, %s, %s, %d refs, %d bytes\n", b.ID, b.RepoName, kind,
			b.CreatedUnix.AsTime().UTC().Format(time.RFC3339), len(b.Refs), b.Size); err != nil {
			return err
		}
	}
	return nil
}

// parseRestoreTime reads --at: an RFC 3339 time, or a date for the end of that day in UTC.
func parseRestoreTime(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix(), nil
	}
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return 0, errors.New("--at: use RFC 3339 or YYYY-MM-DD")
	}
	return t.Add(24*time.Hour - time.Second).Unix(), nil
}

func runRepoBundleRestore(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	setting.MustInstalled()
	if c.IsSet("bundle") && c.IsSet("at") {
		return errors.New("use --bundle or --at, not both")
	}
	at, err := parseRestoreTime(c.String("at"))
	if err != nil {
		return err
	}
	text, extra := private.RestoreRepoBundle(ctx, private.RepoBundleRestoreParams{
		Doer: c.String("doer"), SourceRepoID: c.Int64("repo-id"), BundleID: c.Int64("bundle"), At: at,
		Owner: c.String("owner"), Name: c.String("name"), Force: c.Bool("force"),
	})
	if extra.HasError() {
		return errors.New(extra.UserMsg)
	}
	_, err = fmt.Fprintln(c.Root().Writer, text)
	return err
}

func runRepoBundleRestoreProject(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	setting.MustInstalled()
	at, err := parseRestoreTime(c.String("at"))
	if err != nil {
		return err
	}
	text, extra := private.RestoreProjectRepoBundles(ctx, private.RepoBundleProjectRestoreParams{
		Doer: c.String("doer"), ProjectID: c.Int64("project-id"), At: at, TargetProject: c.Int64("target-project"),
		Force: c.Bool("force"), DryRun: c.Bool("dry-run"),
	})
	if extra.HasError() {
		return errors.New(extra.UserMsg)
	}
	_, err = fmt.Fprintln(c.Root().Writer, text)
	return err
}
