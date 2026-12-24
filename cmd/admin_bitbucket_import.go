// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"forgejo.org/modules/json"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
	"forgejo.org/services/migrations"

	"github.com/urfave/cli/v3"
)

func subcmdBitbucketImport() *cli.Command {
	return &cli.Command{
		Name:  "bitbucket-import",
		Usage: "Import the projects and repositories of a Bitbucket Data Center server into an organization",
		Description: "The access token is read from the file given with --token-file, or else from the BITBUCKET_TOKEN " +
			"environment variable. The import runs in the server as --doer, a site admin or an owner of --org. " +
			"A run with the same flags resumes an interrupted one: it skips the repositories already imported and " +
			"continues a partial one where it stopped.",
		Before: noDanglingArgs,
		Action: runBitbucketImport,
		Flags: []cli.Flag{
			&cli.StringFlag{Name: "server", Usage: "Base URL of the Bitbucket server, e.g. https://bitbucket.example.com", Required: true},
			&cli.StringFlag{Name: "org", Usage: "Organization to import into", Required: true},
			&cli.StringFlag{Name: "doer", Usage: "User the import runs as", Required: true},
			&cli.StringSliceFlag{Name: "project", Usage: "Key of a project to import (repeatable); every project the token can read if absent"},
			&cli.BoolFlag{Name: "dry-run", Usage: "List what would be imported and change nothing"},
			&cli.BoolFlag{Name: "no-pull-requests", Usage: "Don't import pull requests, their comments and reviews"},
			&cli.StringFlag{Name: "csv", Usage: "Write the old and new URLs of the repositories to this CSV file"},
			&cli.BoolFlag{Name: "skip-unmapped", Usage: "Import the rest when a branch permission can't be mapped (any ref, tags, other refs, a branching model matcher the model doesn't have, or one on a project) instead of stopping"},
			&cli.BoolFlag{Name: "archive-source", Usage: "Archive (make read-only) each Bitbucket repository once it is imported whole; needs admin rights on it"},
			&cli.BoolFlag{Name: "import-users", Usage: "Import the users, user groups, group memberships and user SSH keys of the imported content through Bitbucket's admin API, creating missing users without a password; needs a site administrator as --doer and a token with Bitbucket admin rights"},
			&cli.StringFlag{Name: "report-dir", Value: ".", Usage: "Directory of the run reports: each run adds a timestamped JSON file, which also sums up the earlier runs"},
			&cli.StringFlag{Name: "key-expiry", Usage: "Latest expiry (YYYY-MM-DD) of the imported deploy keys and user SSH keys; needed when neither Bitbucket nor the policy sets one"},
			&cli.FloatFlag{Name: "requests-per-second", Value: migrations.BitbucketDefaultRequestsPerSecond, Usage: "Most REST requests per second the run sends to Bitbucket (more than 0)"},
			&cli.StringFlag{Name: "username", Hidden: true, Usage: "Deprecated, ignored: the token is sent as a bearer"},
			&cli.StringFlag{Name: "token-file", Usage: "File holding the Bitbucket access token"},
		},
	}
}

func runBitbucketImport(ctx context.Context, c *cli.Command) error {
	if rps := c.Float("requests-per-second"); !(rps > 0) || math.IsInf(rps, 0) {
		return errors.New("--requests-per-second must be a positive number")
	}
	ctx, cancel := installSignals(ctx)
	defer cancel()
	setting.MustInstalled()
	if c.IsSet("username") {
		_, _ = fmt.Fprintln(c.Root().ErrWriter, "Warning: --username is deprecated and ignored: the token is sent as a bearer.")
	}

	token, err := bitbucketToken(c.String("token-file"))
	if err != nil {
		return err
	}
	params := bitbucketImportParams(c, token)
	reportDir := c.String("report-dir")
	if err := checkBitbucketReportDir(reportDir); err != nil {
		return fmt.Errorf("--report-dir: %w", err)
	}
	run := &bitbucketRun{
		Started: time.Now().UTC(), Server: util.SanitizeCredentialURLs(params.Server), Org: params.Org, Doer: params.Doer,
		Projects: params.Projects, DryRun: params.DryRun, ArchiveSource: params.ArchiveSource, ImportUsers: params.ImportUsers,
	}
	text, extra := private.BitbucketImport(ctx, params)
	run.Finished = time.Now().UTC()
	var report migrations.BitbucketImportReport
	if extra.HasError() {
		run.Error = util.StripControl(extra.UserMsg)
	} else if err := json.Unmarshal([]byte(text), &report); err != nil {
		return err
	}
	run.BitbucketImportReport = report
	var csvErr error
	if !extra.HasError() {
		printBitbucketReport(c.Root().Writer, &report)
		if path := c.String("csv"); path != "" {
			csvErr = writeBitbucketCSVFile(path, &report)
		}
	}
	// The import has run: a run report that can't be written is only a warning.
	if path, err := writeBitbucketRun(reportDir, run); err != nil {
		_, _ = fmt.Fprintf(c.Root().ErrWriter, "Warning: the run report was not written: %v\n", err)
	} else if extra.HasError() {
		_, _ = fmt.Fprintf(c.Root().ErrWriter, "Run report: %s\n", path)
	} else {
		printBitbucketSummary(c.Root().Writer, run, path)
	}
	if extra.HasError() {
		return handleCliResponseExtra(extra)
	}
	if csvErr != nil {
		return csvErr
	}
	if report.Blocked {
		return errors.New("nothing was imported: resolve the conflicts above and run again")
	}
	return nil
}

func bitbucketImportParams(c *cli.Command, token string) private.BitbucketImportParams {
	return private.BitbucketImportParams{
		Doer:              c.String("doer"),
		Org:               c.String("org"),
		Server:            c.String("server"),
		Token:             token,
		Projects:          c.StringSlice("project"),
		DryRun:            c.Bool("dry-run"),
		PullRequests:      !c.Bool("no-pull-requests"),
		KeyExpiry:         c.String("key-expiry"),
		SkipUnmapped:      c.Bool("skip-unmapped"),
		ArchiveSource:     c.Bool("archive-source"),
		ImportUsers:       c.Bool("import-users"),
		RequestsPerSecond: c.Float("requests-per-second"),
	}
}

func writeBitbucketCSVFile(path string, report *migrations.BitbucketImportReport) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := writeBitbucketCSV(f, report); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// bitbucketToken reads the token from the file, or else from BITBUCKET_TOKEN: never from the command line.
func bitbucketToken(file string) (string, error) {
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	if token := os.Getenv("BITBUCKET_TOKEN"); token != "" {
		return token, nil
	}
	return "", errors.New("set BITBUCKET_TOKEN or --token-file")
}

func printBitbucketReport(w io.Writer, report *migrations.BitbucketImportReport) {
	for _, item := range report.Items {
		line := fmt.Sprintf("%-12s %-10s %s -> %s", item.Kind, item.Status, item.Bitbucket, item.Name)
		if item.Target != "" {
			parts := []string{item.Target}
			if item.Access != "" {
				parts = append(parts, item.Access)
			}
			if item.Expires != "" {
				parts = append(parts, "expires "+item.Expires)
			}
			line += " on " + strings.Join(parts, ", ")
		}
		if item.NewHTTP != "" {
			line += " (" + item.NewHTTP + ")"
		}
		if item.Reason != "" {
			line += ": " + item.Reason
		}
		_, _ = fmt.Fprintln(w, util.StripControl(line))
	}
}

func writeBitbucketCSV(w io.Writer, report *migrations.BitbucketImportReport) error {
	out := csv.NewWriter(w)
	_ = out.Write([]string{"kind", "bitbucket", "name", "status", "old_http", "old_ssh", "old_web", "new_https", "new_ssh", "new_web"})
	for _, item := range report.Items {
		if item.Kind != "project" && item.Kind != "repository" {
			continue // the CSV holds the URLs only
		}
		row := []string{item.Kind, item.Bitbucket, item.Name, item.Status, item.OldHTTP, item.OldSSH, item.OldWeb, item.NewHTTP, item.NewSSH, item.NewWeb}
		for i := range row {
			row[i] = util.CSVSafe(util.StripControl(row[i]))
		}
		_ = out.Write(row)
	}
	out.Flush()
	return out.Error()
}
