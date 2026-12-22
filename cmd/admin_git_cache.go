// Copyright 2026 The gitdepo Authors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"errors"
	"fmt"

	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/git/packcache"
	"forgejo.org/modules/setting"

	"github.com/urfave/cli/v3"
)

func subcmdGitCache() *cli.Command {
	return &cli.Command{
		Name:  "git-cache",
		Usage: "Manage the local disk cache of clone and fetch packs ([git.cache])",
		Commands: []*cli.Command{{
			Name: "purge",
			Usage: "Remove the cached packs of this node, of one repository or of all. Builds in progress are left: " +
				"they are of the repository's current state",
			Before: noDanglingArgs,
			Action: runGitCachePurge,
			Flags: []cli.Flag{
				&cli.StringFlag{Name: "repo", Usage: "Only the packs of this repository: owner/name or owner/project/name"},
			},
		}},
	}
}

func runGitCachePurge(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	if err := initDB(ctx); err != nil {
		return err
	}
	if !setting.GitCache.Enabled {
		return errors.New("[git.cache] is not enabled")
	}
	var repoID int64
	if name := c.String("repo"); name != "" {
		repo, err := repo_model.GetRepositoryByFullName(ctx, name)
		if err != nil {
			return err
		}
		repoID = repo.ID
	}
	n, err := packcache.Purge(git.PackCacheOptions(), repoID)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(c.Root().Writer, "Removed %d cached packs\n", n)
	return err
}
