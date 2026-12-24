// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"forgejo.org/modules/json"
	"forgejo.org/modules/private"
	"forgejo.org/services/migrations"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"
)

func TestBitbucketImportToken(t *testing.T) {
	var names []string
	for _, f := range subcmdBitbucketImport().Flags {
		assert.NotContains(t, f.Names(), "token", "the token is never a command-line argument")
		names = append(names, f.Names()...)
	}
	assert.Contains(t, names, "key-expiry")

	cmd := subcmdBitbucketImport()
	var params private.BitbucketImportParams
	cmd.Action = func(_ context.Context, c *cli.Command) error {
		params = bitbucketImportParams(c, "tok")
		return nil
	}
	require.NoError(t, cmd.Run(t.Context(), []string{"bitbucket-import", "--server", "https://bb.example.com", "--org", "org3", "--doer", "user2", "--key-expiry", "2030-01-02", "--project", "PAY", "--skip-unmapped", "--archive-source", "--import-users", "--username", "jdoe"}), "--username is still accepted, and ignored")
	assert.Equal(t, private.BitbucketImportParams{Doer: "user2", Org: "org3", Server: "https://bb.example.com", Token: "tok", Projects: []string{"PAY"}, PullRequests: true, KeyExpiry: "2030-01-02", SkipUnmapped: true, ArchiveSource: true, ImportUsers: true, RequestsPerSecond: 10}, params)

	require.NoError(t, cmd.Run(t.Context(), []string{"bitbucket-import", "--server", "https://bb.example.com", "--org", "org3", "--doer", "user2", "--requests-per-second", "2.5"}))
	assert.InDelta(t, 2.5, params.RequestsPerSecond, 0)
	for _, rps := range []string{"0", "-1"} {
		err := subcmdBitbucketImport().Run(t.Context(), []string{"bitbucket-import", "--server", "https://bb.example.com", "--org", "org3", "--doer", "user2", "--requests-per-second", rps})
		require.ErrorContains(t, err, "--requests-per-second must be a positive number", rps)
	}

	t.Setenv("BITBUCKET_TOKEN", "")
	_, err := bitbucketToken("")
	require.Error(t, err)

	t.Setenv("BITBUCKET_TOKEN", "from-env")
	token, err := bitbucketToken("")
	require.NoError(t, err)
	assert.Equal(t, "from-env", token)

	file := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(file, []byte("from-file\n"), 0o600))
	token, err = bitbucketToken(file)
	require.NoError(t, err)
	assert.Equal(t, "from-file", token, "the file wins")
}

func TestBitbucketImportOutput(t *testing.T) {
	report := &migrations.BitbucketImportReport{Items: []*migrations.BitbucketImportItem{
		{Kind: "project", Bitbucket: "PAY", Name: "org3/pay", Status: "planned"},
		{Kind: "repository", Bitbucket: "PAY/api", Name: "org3/pay/api", Status: "conflict", Reason: "bad\x1b[2Jname\r\n", OldSSH: "=HYPERLINK(\"x\")", OldHTTP: "https://bb.example.com/scm/pay/api.git"},
		{Kind: "repository", Bitbucket: "PAY/web", Name: "org3/pay/web", Status: "created", NewHTTP: "https://gitdepo.example.com/org3/pay/web.git"},
		{Kind: "key", Bitbucket: "PAY key 1", Name: "ci", Target: "org3/pay", Status: "planned", Access: "read", Expires: "2030-01-02"},
	}}

	var out bytes.Buffer
	printBitbucketReport(&out, report)
	assert.NotContains(t, out.String(), "\x1b")
	assert.Equal(t, 4, strings.Count(out.String(), "\n"), "one line per item")
	assert.Contains(t, out.String(), "on org3/pay, read, expires 2030-01-02")
	assert.Contains(t, out.String(), "https://gitdepo.example.com/org3/pay/web.git", "the new URL is printed")

	out.Reset()
	require.NoError(t, writeBitbucketCSV(&out, report))
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	require.Len(t, lines, 4, "a header and a row per project and repository")
	assert.True(t, strings.HasPrefix(lines[0], "kind,"))
	assert.True(t, strings.HasPrefix(lines[1], "project,PAY,"))
	assert.Contains(t, lines[2], `'=HYPERLINK`)
	assert.Contains(t, lines[2], "https://bb.example.com/scm/pay/api.git")
}

func TestBitbucketRunReports(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	item := func(kind, bitbucket, status string) *migrations.BitbucketImportItem {
		return &migrations.BitbucketImportItem{Kind: kind, Bitbucket: bitbucket, Status: status}
	}
	run := func(started time.Time, org string, dryRun bool, items ...*migrations.BitbucketImportItem) *bitbucketRun {
		return &bitbucketRun{Started: started, Server: "https://bb.example.com", Org: org, DryRun: dryRun, BitbucketImportReport: migrations.BitbucketImportReport{Items: items}}
	}

	// an interrupted run: web failed and zeta wasn't reached
	first := run(at, "org3", false, item("project", "PAY", "created"), item("repository", "PAY/api", "created"),
		item("repository", "PAY/web", "failed"), item("repository", "PAY/zeta", "failed"), item("rule", "PAY/api main", "partial"))
	path, err := writeBitbucketRun(dir, first)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "bitbucket-import-org3-20261222T100000Z.json"), path)
	assert.Equal(t, bitbucketCounts{"project": {"created": 1}, "repository": {"created": 1, "failed": 2}, "rule": {"partial": 1}}, first.Summary)
	assert.Equal(t, first.Summary, first.Totals)
	assert.Equal(t, 1, first.Runs)

	// a dry run and a run into another organization count for nothing
	_, err = writeBitbucketRun(dir, run(at.Add(time.Minute), "org3", true, item("repository", "PAY/web", "planned")))
	require.NoError(t, err)
	_, err = writeBitbucketRun(dir, run(at.Add(time.Minute), "../other", false, item("repository", "PAY/web", "created")))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bitbucket-import-org3-garbage.json"), []byte("{"), 0o600))

	// the resumed run, in the same second as the first: a new file, never the first one
	second := run(at, "org3", false, item("project", "PAY", "reused"), item("repository", "PAY/api", "reused"),
		item("repository", "PAY/web", "created"), item("repository", "PAY/zeta", "created"), item("rule", "PAY/api main", "partial"))
	path, err = writeBitbucketRun(dir, second)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "bitbucket-import-org3-20261222T100000Z-1.json"), path)
	assert.Equal(t, bitbucketCounts{"project": {"reused": 1}, "repository": {"created": 2, "reused": 1}, "rule": {"partial": 1}}, second.Summary)
	assert.Equal(t, bitbucketCounts{"project": {"reused": 1}, "repository": {"created": 2, "reused": 1}, "rule": {"partial": 1}}, second.Totals)
	assert.Equal(t, 2, second.Runs)

	// items without a Bitbucket name (teams) are told apart by their name in gitdepo
	team := func(name string) *migrations.BitbucketImportItem {
		return &migrations.BitbucketImportItem{Kind: "team", Name: name, Target: "org3/pay", Status: "created"}
	}
	third := run(at.Add(2*time.Minute), "org3", false, team("pay-read"), team("pay-write"))
	_, err = writeBitbucketRun(dir, third)
	require.NoError(t, err)
	assert.Equal(t, 2, third.Totals["team"]["created"])

	b, err := os.ReadFile(filepath.Join(dir, "bitbucket-import-org3-20261222T100000Z.json"))
	require.NoError(t, err)
	var stored bitbucketRun
	require.NoError(t, json.Unmarshal(b, &stored))
	assert.Len(t, stored.Items, 5, "the first report is kept as it was")
	assert.FileExists(t, filepath.Join(dir, "bitbucket-import-.._other-20261222T100100Z.json"), "the organization can't leave the directory")

	var out bytes.Buffer
	printBitbucketSummary(&out, second, path)
	assert.Contains(t, out.String(), "All 2 run(s)", "the summary printed with the second run")
	assert.Contains(t, out.String(), "  repository         2 created, 1 reused\n")
}

func TestBitbucketReportDirCheck(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, checkBitbucketReportDir(dir))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "the check leaves nothing behind")

	require.Error(t, checkBitbucketReportDir(filepath.Join(dir, "missing")))
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	require.Error(t, checkBitbucketReportDir(file), "a file is no directory")
}
