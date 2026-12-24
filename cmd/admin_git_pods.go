// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"errors"

	"forgejo.org/modules/setting"
	"forgejo.org/services/gitpods"

	"github.com/urfave/cli/v3"
)

func subcmdGitPods() *cli.Command {
	return &cli.Command{
		Name:  "git-pods",
		Usage: "Project Git pods ([git_pods], docs/git-pods.md)",
		Commands: []*cli.Command{{
			Name: "pv-manifests",
			Usage: "Print the PersistentVolume of every project share in use, for PERSISTENT_VOLUMES = true: apply it with " +
				"cluster rights (kubectl apply -f -). Reads the database only, never the cluster",
			Before: noDanglingArgs,
			Action: runGitPodsPVManifests,
			Flags: []cli.Flag{
				&cli.StringFlag{Name: "nfs-server", Usage: "Local provider: the NFS server of the shares root"},
				&cli.StringFlag{Name: "nfs-path", Usage: "Local provider: the exported path of the shares root"},
			},
		}},
	}
}

func runGitPodsPVManifests(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	if err := initDB(ctx); err != nil {
		return err
	}
	if !setting.GitPods.Enabled || !setting.GitPods.PersistentVolumes {
		return errors.New("[git_pods] ENABLED and PERSISTENT_VOLUMES are not both on")
	}
	return gitpods.PVManifests(ctx, c.Root().Writer, gitpods.PVOptions{NFSServer: c.String("nfs-server"), NFSPath: c.String("nfs-path")})
}
