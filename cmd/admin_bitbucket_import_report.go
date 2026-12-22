// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"forgejo.org/modules/json"
	"forgejo.org/services/migrations"
)

// bitbucketRun is the report file of one `admin bitbucket-import` run.
type bitbucketRun struct {
	Started       time.Time `json:"started"`
	Finished      time.Time `json:"finished"`
	Server        string    `json:"server"`
	Org           string    `json:"org"`
	Doer          string    `json:"doer"`
	Projects      []string  `json:"projects,omitempty"`
	DryRun        bool      `json:"dry_run"`
	ArchiveSource bool      `json:"archive_source"`
	ImportUsers   bool      `json:"import_users"`
	Error         string    `json:"error,omitempty"` // the run stopped before its report
	migrations.BitbucketImportReport
	Summary bitbucketCounts `json:"summary"` // of this run
	Runs    int             `json:"runs"`    // the runs, dry runs left out, the totals cover
	Totals  bitbucketCounts `json:"totals"`  // the latest status of every item over those runs
}

// bitbucketCounts counts items by kind and status.
type bitbucketCounts map[string]map[string]int

func (c bitbucketCounts) add(item *migrations.BitbucketImportItem) {
	if c[item.Kind] == nil {
		c[item.Kind] = map[string]int{}
	}
	c[item.Kind][item.Status]++
}

func countBitbucketItems(items []*migrations.BitbucketImportItem) bitbucketCounts {
	c := bitbucketCounts{}
	for _, item := range items {
		c.add(item)
	}
	return c
}

// bitbucketTotals counts the latest status of every item, by its kind, names and target, over the runs in
// order; dry runs change nothing and are left out.
func bitbucketTotals(runs []*bitbucketRun) (bitbucketCounts, int) {
	latest := map[string]*migrations.BitbucketImportItem{}
	n := 0
	for _, run := range runs {
		if run.DryRun {
			continue
		}
		n++
		for _, item := range run.Items {
			latest[item.Kind+"\x00"+item.Bitbucket+"\x00"+item.Name+"\x00"+item.Target] = item
		}
	}
	return countBitbucketItems(slices.Collect(maps.Values(latest))), n
}

var unsafeFileChars = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// checkBitbucketReportDir checks that dir is a directory a report can be written to, before the import runs.
func checkBitbucketReportDir(dir string) error {
	f, err := os.CreateTemp(dir, ".bitbucket-import-check-*")
	if err != nil {
		return err
	}
	_ = f.Close()
	return os.Remove(f.Name())
}

// writeBitbucketRun writes the run's report as a new file in dir, never replacing one, with the totals of every run
// from the same server into the same organization whose report is in dir. It returns the file.
func writeBitbucketRun(dir string, run *bitbucketRun) (string, error) {
	prefix := "bitbucket-import-" + unsafeFileChars.ReplaceAllString(run.Org, "_") + "-"
	runs, err := readBitbucketRuns(dir, prefix, run)
	if err != nil {
		return "", err
	}
	runs = append(runs, run)
	run.Summary = countBitbucketItems(run.Items)
	run.Totals, run.Runs = bitbucketTotals(runs)
	b, err := json.MarshalIndent(run, "", "  ")
	if err != nil {
		return "", err
	}
	base := prefix + run.Started.Format("20060102T150405Z")
	for i := range 100 {
		path := filepath.Join(dir, base+".json")
		if i > 0 {
			path = filepath.Join(dir, fmt.Sprintf("%s-%d.json", base, i))
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		} else if err != nil {
			return "", err
		}
		if _, err := f.Write(append(b, '\n')); err != nil {
			_ = f.Close()
			return "", err
		}
		return path, f.Close()
	}
	return "", fmt.Errorf("%s: too many reports in the same second", base)
}

// readBitbucketRuns reads the earlier reports in dir of runs from the server of run into its organization, oldest
// first. A file that can't be read as a report is left out.
func readBitbucketRuns(dir, prefix string, run *bitbucketRun) ([]*bitbucketRun, error) {
	names, err := filepath.Glob(filepath.Join(dir, prefix+"*.json"))
	if err != nil {
		return nil, err
	}
	var runs []*bitbucketRun
	for _, name := range names {
		b, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		var r bitbucketRun
		if json.Unmarshal(b, &r) != nil || r.Server != run.Server || r.Org != run.Org {
			continue
		}
		runs = append(runs, &r)
	}
	slices.SortStableFunc(runs, func(a, b *bitbucketRun) int { return a.Started.Compare(b.Started) })
	return runs, nil
}

func formatBitbucketCounts(c bitbucketCounts) []string {
	var lines []string
	for _, kind := range slices.Sorted(maps.Keys(c)) {
		var parts []string
		for _, status := range slices.Sorted(maps.Keys(c[kind])) {
			parts = append(parts, fmt.Sprintf("%d %s", c[kind][status], status))
		}
		lines = append(lines, fmt.Sprintf("  %-18s %s", kind, strings.Join(parts, ", ")))
	}
	return lines
}

func printBitbucketSummary(w io.Writer, run *bitbucketRun, path string) {
	_, _ = fmt.Fprintln(w, "This run:")
	for _, line := range formatBitbucketCounts(run.Summary) {
		_, _ = fmt.Fprintln(w, line)
	}
	_, _ = fmt.Fprintf(w, "All %d run(s), the latest status of each item:\n", run.Runs)
	for _, line := range formatBitbucketCounts(run.Totals) {
		_, _ = fmt.Fprintln(w, line)
	}
	_, _ = fmt.Fprintf(w, "Run report: %s\n", path)
}
