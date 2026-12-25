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

func subcmdProjectSnapshot() *cli.Command {
	doer := &cli.StringFlag{Name: "doer", Usage: "Site administrator the command runs as", Required: true}
	return &cli.Command{
		Name:  "project-snapshot",
		Usage: "List, take, delete and restore snapshots of project shares (Azure Files; see [backups] PROJECT_SNAPSHOTS)",
		Commands: []*cli.Command{{
			Name:   "list",
			Usage:  "List the snapshots of a project, newest first",
			Before: noDanglingArgs,
			Action: runProjectSnapshotList,
			Flags:  []cli.Flag{&cli.Int64Flag{Name: "project-id", Usage: "The project's ID (it may be deleted)", Required: true}},
		}, {
			Name:   "take",
			Usage:  "Take a snapshot of a project's share now",
			Before: noDanglingArgs,
			Action: runProjectSnapshot("take"),
			Flags: []cli.Flag{
				&cli.Int64Flag{Name: "project-id", Usage: "The project's ID", Required: true},
				&cli.BoolFlag{Name: "pause-writes", Usage: "Pause the writes of every repository of the project for the snapshot, so all are at one consistent point; refused when they can't be paused within [backups] PROJECT_SNAPSHOT_WRITE_PAUSE (5s when off)"},
				doer,
			},
		}, {
			Name:   "delete",
			Usage:  "Delete a snapshot",
			Before: noDanglingArgs,
			Action: runProjectSnapshot("delete"),
			Flags:  []cli.Flag{&cli.Int64Flag{Name: "id", Usage: "The snapshot's ID (see list)", Required: true}, doer},
		}, {
			Name: "restore",
			Usage: "Restore the repositories of a project from a snapshot, in place or into a new project. The repositories " +
				"are read-only meanwhile; each comes back with the refs of its pull requests that still exist, and with --wikis its wiki (LFS objects, issues and pull requests are not restored)",
			Before: noDanglingArgs,
			Action: runProjectSnapshot("restore"),
			Flags: []cli.Flag{
				&cli.Int64Flag{Name: "id", Usage: "The snapshot's ID (see list)", Required: true},
				&cli.StringFlag{Name: "new-project", Usage: "Restore into a new project of this name in the snapshot's organization, not in place"},
				&cli.BoolFlag{Name: "dry-run", Usage: "Run every check and show what a restore would do, changing nothing"},
				&cli.BoolFlag{Name: "wikis", Usage: "Restore the wikis too. A secret purge doesn't cover wikis: a wiki restored from the snapshot can bring back history removed since"},
				doer,
			},
		}},
	}
}

func runProjectSnapshotList(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	if err := initDB(ctx); err != nil {
		return err
	}
	snapshots, err := repo_model.FindProjectSnapshots(ctx, c.Int64("project-id"))
	if err != nil {
		return err
	}
	for _, s := range snapshots {
		line := fmt.Sprintf("snapshot %d: %s of share %s, %s, %d repositories", s.ID, s.SnapshotID, s.Share,
			s.CreatedUnix.AsTime().UTC().Format(time.RFC3339), len(s.Repos))
		if len(s.PurgedRepoIDs) > 0 {
			line += fmt.Sprintf(", purged repositories %v (never restored from it)", s.PurgedRepoIDs)
		}
		if s.WritesPaused {
			line += ", writes paused"
		}
		if _, err := fmt.Fprintln(c.Root().Writer, line); err != nil {
			return err
		}
	}
	return nil
}

func runProjectSnapshot(action string) cli.ActionFunc {
	return func(ctx context.Context, c *cli.Command) error {
		ctx, cancel := installSignals(ctx)
		defer cancel()
		setting.MustInstalled()
		text, extra := private.ProjectSnapshot(ctx, private.ProjectSnapshotParams{
			Action: action, Doer: c.String("doer"), ProjectID: c.Int64("project-id"), SnapshotID: c.Int64("id"),
			NewProject: c.String("new-project"), DryRun: c.Bool("dry-run"), Wikis: c.Bool("wikis"),
			PauseWrites: c.Bool("pause-writes"),
		})
		if extra.HasError() {
			return errors.New(extra.UserMsg)
		}
		_, err := fmt.Fprintln(c.Root().Writer, text)
		return err
	}
}
