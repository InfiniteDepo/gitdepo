// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	backup_model "forgejo.org/models/backup"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	backup_service "forgejo.org/services/backup"

	"github.com/urfave/cli/v3"
)

func backupPolicyFlag() *cli.StringFlag {
	return &cli.StringFlag{Name: "policy", Usage: "Name of the backup policy", Required: true}
}

func subcmdBackup() *cli.Command {
	return &cli.Command{
		Name:  "backup",
		Usage: "Manage backup policies (scheduled backups of repositories and organizations to a [backup.profile.<name>] of app.ini) and backup notification channels",
		Commands: []*cli.Command{{
			Name:   "list",
			Usage:  "List the backup policies with their last run",
			Before: noDanglingArgs,
			Action: runBackupList,
		}, {
			Name:   "runs",
			Usage:  "List the runs of a backup policy, newest first",
			Before: noDanglingArgs,
			Action: runBackupRuns,
			Flags:  []cli.Flag{backupPolicyFlag(), &cli.IntFlag{Name: "limit", Value: 20, Usage: "The most runs to list"}},
		}, {
			Name:   "run",
			Usage:  "Run a backup policy now, in the server, and wait for the run to end",
			Before: noDanglingArgs,
			Action: runBackupRun,
			Flags:  []cli.Flag{backupPolicyFlag()},
		}, {
			Name:   "create",
			Usage:  "Create a backup policy",
			Before: noDanglingArgs,
			Action: runBackupCreate,
			Flags: []cli.Flag{
				&cli.StringFlag{Name: "name", Usage: "Name of the policy", Required: true},
				&cli.StringSliceFlag{Name: "repo", Usage: "A repository to back up, owner/name or owner/project/name (repeat the flag for several)"},
				&cli.StringSliceFlag{Name: "org", Usage: "An organization whose repositories, now and later, are backed up (repeat the flag for several)"},
				&cli.StringFlag{Name: "schedule", Usage: "Cron schedule, such as \"0 2 * * *\" or @daily", Required: true},
				&cli.StringFlag{Name: "profile", Usage: "The [backup.profile.<name>] to write to", Required: true},
				&cli.StringFlag{Name: "prefix", Usage: "Path in the profile's storage, below its base path"},
				&cli.StringFlag{Name: "tier", Usage: "Storage tier of new bundles: Hot, Cool, Cold or Archive (Azure Blob), STANDARD, STANDARD_IA, GLACIER or DEEP_ARCHIVE (S3)"},
				&cli.IntFlag{Name: "keep-runs", Value: backup_service.DefaultKeepRuns, Usage: "Keep the newest N completed runs"},
				&cli.IntFlag{Name: "keep-days", Usage: "Keep the runs of the last N days"},
				&cli.BoolFlag{Name: "disabled", Usage: "Create the policy without its schedule"},
			},
		}, {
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

func runBackupList(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	if err := initDB(ctx); err != nil {
		return err
	}
	policies, err := backup_model.FindPolicies(ctx)
	if err != nil {
		return err
	}
	for _, p := range policies {
		opts, err := backup_service.Options(ctx, p)
		if err != nil {
			return err
		}
		last := "never run"
		if runs, err := backup_model.FindRuns(ctx, p.ID, 1); err != nil {
			return err
		} else if len(runs) == 1 {
			last = fmt.Sprintf("last run %d %s at %s", runs[0].ID, runs[0].Status, runs[0].StartedUnix.AsTime().UTC().Format(time.RFC3339))
		}
		next := "disabled"
		if p.Enabled {
			next = "next run " + p.NextRunUnix.AsTime().UTC().Format(time.RFC3339)
		}
		if _, err := fmt.Fprintf(c.Root().Writer, "%s: %q to %s/%s (tier %q), repos [%s], orgs [%s], keep %d runs and %d days; %s; %s\n",
			p.Name, p.Schedule, p.Profile, p.Prefix, p.Tier, strings.Join(opts.Repos, " "), strings.Join(opts.Orgs, " "),
			p.KeepRuns, p.KeepDays, next, last); err != nil {
			return err
		}
	}
	return nil
}

func runBackupRuns(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	if err := initDB(ctx); err != nil {
		return err
	}
	p, err := backup_model.GetPolicyByName(ctx, c.String("policy"))
	if err != nil {
		return err
	}
	runs, err := backup_model.FindRuns(ctx, p.ID, c.Int("limit"))
	if err != nil {
		return err
	}
	for _, r := range runs {
		reasons := make([]string, len(r.Errors))
		for i, e := range r.Errors {
			reasons[i] = e.Reason
			if e.RepoID != 0 {
				reasons[i] = fmt.Sprintf("repository %d: %s", e.RepoID, e.Reason)
			}
		}
		if _, err := fmt.Fprintf(c.Root().Writer, "run %d (%s): %s at %s, %d ok, %d failed, %d objects, %d bytes%s\n",
			r.ID, r.TriggeredBy, r.Status, r.StartedUnix.AsTime().UTC().Format(time.RFC3339), r.ReposOK, r.ReposFailed,
			r.ObjectsSent, r.BytesUploaded, strings.Join(append([]string{""}, reasons...), "; ")); err != nil {
			return err
		}
	}
	return nil
}

func runBackupRun(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	setting.MustInstalled()
	text, extra := private.BackupRun(ctx, c.String("policy"))
	if extra.HasError() {
		return errors.New(extra.UserMsg)
	}
	_, err := fmt.Fprintln(c.Root().Writer, text)
	return err
}

func runBackupCreate(ctx context.Context, c *cli.Command) error {
	ctx, cancel := installSignals(ctx)
	defer cancel()
	if err := initDB(ctx); err != nil {
		return err
	}
	p, err := backup_service.CreatePolicy(ctx, backup_service.PolicyOptions{
		Name: c.String("name"), Repos: c.StringSlice("repo"), Orgs: c.StringSlice("org"), Schedule: c.String("schedule"),
		Profile: c.String("profile"), Prefix: c.String("prefix"), Tier: c.String("tier"),
		KeepRuns: c.Int("keep-runs"), KeepDays: c.Int("keep-days"), Enabled: !c.Bool("disabled"),
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(c.Root().Writer, "Backup policy %s created, next run %s\n", p.Name, p.NextRunUnix.AsTime().UTC().Format(time.RFC3339))
	return err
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
