// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"fmt"
	"io"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/services/repomove"

	"github.com/urfave/cli/v3"
)

func subcmdRepoMove() *cli.Command {
	repoFlag := &cli.StringFlag{Name: "repo", Usage: "The repository: owner/name or owner/project/name", Required: true}
	idFlag := &cli.Int64Flag{Name: "id", Usage: "The ID of the move", Required: true}
	return &cli.Command{
		Name: "repo-move",
		Usage: "Move a repository to another storage location (docs/storage-layout.md). The server runs the move: it " +
			"starts within a minute (cron task repo_moves)",
		Commands: []*cli.Command{{
			Name:   "start",
			Usage:  "Start moving a repository to a share: p-<project ID>, o-<organization ID>-direct or u-<user ID>",
			Before: noDanglingArgs,
			Action: runRepoMove(func(ctx context.Context, c *cli.Command, repo *repo_model.Repository) (*repo_model.RepoMove, error) {
				return repomove.Start(ctx, nil, repo, c.String("to"), c.Bool("read-only"))
			}),
			Flags: []cli.Flag{
				repoFlag, &cli.StringFlag{Name: "to", Usage: "The target share", Required: true},
				&cli.BoolFlag{Name: "read-only", Usage: "Refuse pushes, merges and other changes of git data until the move ends"},
			},
		}, {
			Name:   "status",
			Usage:  "Show the moves of a repository, newest first, or one of them",
			Before: noDanglingArgs,
			Action: runRepoMoveStatus,
			Flags:  []cli.Flag{repoFlag, &cli.Int64Flag{Name: "id", Usage: "Only this move"}},
		}, {
			Name:   "cancel",
			Usage:  "Cancel a move before its switch",
			Before: noDanglingArgs,
			Action: runRepoMove(func(ctx context.Context, c *cli.Command, repo *repo_model.Repository) (*repo_model.RepoMove, error) {
				return repomove.Cancel(ctx, repo, c.Int64("id"))
			}),
			Flags: []cli.Flag{repoFlag, idFlag},
		}, {
			Name:   "rollback",
			Usage:  "Move a repository back to where a done move took it from, while its old copy is kept",
			Before: noDanglingArgs,
			Action: runRepoMove(func(ctx context.Context, c *cli.Command, repo *repo_model.Repository) (*repo_model.RepoMove, error) {
				return repomove.Rollback(ctx, nil, repo, c.Int64("id"))
			}),
			Flags: []cli.Flag{repoFlag, idFlag},
		}},
	}
}

// repoMoveCLI loads the repository of a repo-move command; the server's queue doesn't run in the command, so a move
// it starts or cancels is picked up by the server's cron task.
func repoMoveCLI(ctx context.Context, c *cli.Command) (*repo_model.Repository, error) {
	if err := initDB(ctx); err != nil {
		return nil, err
	}
	repomove.Enqueue = func(context.Context, int64) error { return nil }
	return repo_model.GetRepositoryByFullName(ctx, c.String("repo"))
}

func runRepoMove(f func(ctx context.Context, c *cli.Command, repo *repo_model.Repository) (*repo_model.RepoMove, error)) cli.ActionFunc {
	return func(ctx context.Context, c *cli.Command) error {
		ctx, cancel := installSignals(ctx)
		defer cancel()
		repo, err := repoMoveCLI(ctx, c)
		if err != nil {
			return err
		}
		m, err := f(ctx, c, repo)
		if err != nil {
			return err
		}
		return printRepoMove(c.Root().Writer, m)
	}
}

func runRepoMoveStatus(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	repo, err := repoMoveCLI(ctx, c)
	if err != nil {
		return err
	}
	var moves []*repo_model.RepoMove
	if id := c.Int64("id"); id != 0 {
		m, err := repo_model.GetRepoMove(ctx, repo.ID, id)
		if err != nil {
			return err
		}
		moves = append(moves, m)
	} else if moves, err = repo_model.FindRepoMoves(ctx, repo.ID); err != nil {
		return err
	}
	for _, m := range moves {
		if err := printRepoMove(c.Root().Writer, m); err != nil {
			return err
		}
	}
	return nil
}

func printRepoMove(w io.Writer, m *repo_model.RepoMove) error {
	line := fmt.Sprintf("move %d: %s, %s -> %s, %d rounds", m.ID, m.State, m.SourceShare, m.TargetShare, m.Rounds)
	if m.ReadOnly {
		line += ", read-only"
	}
	if m.RollbackOf != 0 {
		line += fmt.Sprintf(", rolls back move %d", m.RollbackOf)
	}
	if m.RetainUntil != 0 {
		line += ", old copy kept until " + m.RetainUntil.AsTime().UTC().Format("2006-01-02 15:04:05Z")
	}
	if m.Error != "" {
		line += ", error: " + m.Error
	}
	_, err := fmt.Fprintln(w, line)
	return err
}
