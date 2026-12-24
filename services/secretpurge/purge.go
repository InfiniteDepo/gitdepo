// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package secretpurge removes objects a user rewrote out of a repository's history from every place gitdepo keeps
// them: reflogs, trial-merge refs and retired packs, and reports the stored copies (snapshots, export chains) that
// may still hold them. gitdepo doesn't rewrite history itself: the objects must no longer be reachable from the
// repository's branches, tags and pull request heads. See docs/backup-pull-requests-and-purge.md.
package secretpurge

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	pull_model "forgejo.org/models/pull"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/globallock"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/util"
)

// MaxObjects is the most objects one purge takes.
const MaxObjects = 1000

// ErrBusy is returned when a push or another change of the repository's git data didn't end in time for a purge.
var ErrBusy = errors.New("the repository is being changed: try again later")

// Copy is a stored copy of a repository's data, taken before the purge, that may still hold the objects.
type Copy struct {
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
}

// CopyStore lists the stored copies of a repository and drops them. Drop returns util.ErrPermissionDenied for
// copies gitdepo must not delete (snapshots).
type CopyStore interface {
	List(ctx context.Context, repo *repo_model.Repository) ([]Copy, error)
	Drop(ctx context.Context, repo *repo_model.Repository, ids []string) error
}

// Snapshots is set by the service that keeps snapshots; nil means this instance keeps no list of them.
var Snapshots CopyStore

// ExportChains is set by the service that keeps export chains; nil means this instance keeps no list of them.
var ExportChains CopyStore

// Options choose what Purge does. Without DryRun = false it only reports.
type Options struct {
	Objects          []string
	DryRun           bool
	DropExportChains bool
}

// Object is the state of an object the purge was given.
type Object struct {
	ID string `json:"id"`
	// Type is what git said before the purge: commit, tree, blob, tag, or missing.
	Type string `json:"type"`
	// ReferencedBy are the refs other than trial-merge refs that still reach the object: the purge can't remove it
	// while they do, delete or rewrite them first.
	ReferencedBy []string `json:"referenced_by"`
	// Gone is true when `git cat-file -e` fails for the object after the purge.
	Gone bool `json:"gone"`
}

// Step is one step of the purge, in order.
type Step struct {
	Name string `json:"name"`
	// Done is true when the step changed something; false in a dry run, and for steps that only report.
	Done  bool     `json:"done"`
	Items []string `json:"items"`
	Note  string   `json:"note,omitempty"`
}

// Report is the result of Purge.
type Report struct {
	DryRun  bool      `json:"dry_run"`
	Objects []*Object `json:"objects"`
	Steps   []*Step   `json:"steps"`
	// Complete is true when every object is gone from the repository; never in a dry run.
	Complete bool `json:"complete"`
}

// ParseObjects checks that ids are full object IDs of repo's object format, and returns them lowercased and without
// duplicates.
func ParseObjects(repo *repo_model.Repository, ids []string) ([]string, error) {
	format := git.ObjectFormatFromName(repo.ObjectFormatName)
	if format == nil {
		return nil, fmt.Errorf("unknown object format %q", repo.ObjectFormatName)
	}
	var out []string
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
		if len(id) != format.FullLength() || !format.IsValid(id) {
			return nil, util.NewInvalidArgumentErrorf("%q is not a full object ID", util.StripControl(id))
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	if len(out) == 0 || len(out) > MaxObjects {
		return nil, util.NewInvalidArgumentErrorf("give between 1 and %d object IDs", MaxObjects)
	}
	return out, nil
}

type purge struct {
	ctx    context.Context
	repo   *repo_model.Repository
	dir    string
	opts   Options
	report *Report
}

func (p *purge) exec(cmd *git.Command) (string, error) {
	stdout, stderr, err := cmd.RunStdString(&git.RunOpts{Dir: p.dir})
	if err != nil {
		return "", fmt.Errorf("%s: %w: %s", cmd.String(), err, strings.TrimSpace(stderr))
	}
	return stdout, nil
}

func lines(s string) []string {
	var out []string
	for l := range strings.SplitSeq(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// Purge runs the ordered removal on repo: reflog expiry, trial-merge refs, retired packs, then reports snapshots and
// export chains (dropping these with DropExportChains), and checks that every object is gone. A dry run changes
// nothing. A real run holds the repository's write lock exclusively, so no push runs during `git gc --prune=now`.
// Every run is recorded in the audit log.
func Purge(ctx context.Context, repo *repo_model.Repository, opts Options) (*Report, error) {
	objects, err := ParseObjects(repo, opts.Objects)
	if err != nil {
		return nil, err
	}
	opts.Objects = objects
	if !opts.DryRun {
		held, release, err := lockExclusive(ctx, repo.ID)
		if err != nil {
			return nil, err
		}
		defer release()
		ctx = held
		// the location can't change while the lock is held
		if repo, err = repo_model.GetRepositoryByID(ctx, repo.ID); err != nil {
			return nil, err
		}
	}
	p := &purge{ctx: ctx, repo: repo, dir: repo.RepoPath(), opts: opts, report: &Report{DryRun: opts.DryRun}}
	if err := p.run(); err != nil {
		return nil, err
	}
	err = repo_model.RecordRepo(ctx, "repo.objects.purged", repo, map[string]any{
		"objects": objects, "dry_run": opts.DryRun, "complete": p.report.Complete,
	})
	return p.report, err
}

func (p *purge) run() error {
	trialRefs := map[string]bool{}
	for _, id := range p.opts.Objects {
		obj, trial, err := p.inspect(id)
		if err != nil {
			return err
		}
		for _, ref := range trial {
			trialRefs[ref] = true
		}
		p.report.Objects = append(p.report.Objects, obj)
	}
	for _, step := range []func() (*Step, error){
		p.expireReflogs,
		func() (*Step, error) { return p.deleteTrialRefs(trialRefs) },
		p.prunePacks,
		p.snapshots,
		p.exportChains,
	} {
		s, err := step()
		if err != nil {
			return err
		}
		p.report.Steps = append(p.report.Steps, s)
	}
	p.report.Complete = !p.opts.DryRun
	for _, obj := range p.report.Objects {
		_, err := p.exec(git.NewCommand(p.ctx, "cat-file", "-e").AddDynamicArguments(obj.ID))
		obj.Gone = err != nil
		p.report.Complete = p.report.Complete && obj.Gone
	}
	return nil
}

// isTrialRef tells the refs gitdepo writes to test a merge: the merge queue's build branches and pull request merge
// refs. They are deleted when they reach a purged object.
func isTrialRef(ref string) bool {
	if strings.HasPrefix(ref, git.BranchPrefix+pull_model.MergeQueueBranchPrefix) {
		return true
	}
	return strings.HasPrefix(ref, git.PullPrefix) && strings.HasSuffix(ref, "/merge")
}

// inspect returns the object's type and the refs that reach it, trial-merge refs apart.
func (p *purge) inspect(id string) (*Object, []string, error) {
	obj := &Object{ID: id, Type: "missing", ReferencedBy: []string{}}
	typ, err := p.exec(git.NewCommand(p.ctx, "cat-file", "-t").AddDynamicArguments(id))
	if err != nil {
		return obj, nil, nil //nolint:nilerr // a missing object has nothing to purge
	}
	obj.Type = strings.TrimSpace(typ)
	var holders []string
	switch obj.Type {
	case "commit":
		out, err := p.exec(git.NewCommand(p.ctx, "for-each-ref", "--format=%(refname)").AddOptionFormat("--contains=%s", id))
		if err != nil {
			return nil, nil, err
		}
		holders = lines(out)
	case "tree", "blob":
		// the commits that add or remove the object; a ref that reaches one of them reaches the object
		out, err := p.exec(git.NewCommand(p.ctx, "log", "--all", "--format=%H").AddOptionFormat("--find-object=%s", id))
		if err != nil {
			return nil, nil, err
		}
		if commits := lines(out); len(commits) > 0 {
			cmd := git.NewCommand(p.ctx, "for-each-ref", "--format=%(refname)")
			for _, c := range commits {
				cmd.AddOptionFormat("--contains=%s", c)
			}
			if out, err = p.exec(cmd); err != nil {
				return nil, nil, err
			}
			holders = lines(out)
		}
	}
	out, err := p.exec(git.NewCommand(p.ctx, "for-each-ref", "--format=%(refname)").AddOptionFormat("--points-at=%s", id))
	if err != nil {
		return nil, nil, err
	}
	var trial []string
	for _, ref := range append(holders, lines(out)...) {
		switch {
		case isTrialRef(ref):
			trial = append(trial, ref)
		case !slices.Contains(obj.ReferencedBy, ref):
			obj.ReferencedBy = append(obj.ReferencedBy, ref)
		}
	}
	return obj, trial, nil
}

// expireReflogs expires every reflog entry: a reflog keeps a rewritten branch's old commits reachable.
func (p *purge) expireReflogs() (*Step, error) {
	s := &Step{Name: "reflog", Items: []string{}}
	logs := filepath.Join(p.dir, "logs")
	err := filepath.WalkDir(logs, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(logs, path)
			s.Items = append(s.Items, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil || p.opts.DryRun || len(s.Items) == 0 {
		return s, err
	}
	_, err = p.exec(git.NewCommand(p.ctx, "reflog", "expire", "--expire=now", "--expire-unreachable=now", "--all"))
	s.Done = err == nil
	return s, err
}

func (p *purge) deleteTrialRefs(refs map[string]bool) (*Step, error) {
	s := &Step{Name: "trial_merge_refs", Items: []string{}}
	for ref := range refs {
		s.Items = append(s.Items, ref)
	}
	slices.Sort(s.Items)
	if p.opts.DryRun {
		return s, nil
	}
	for _, ref := range s.Items {
		if _, err := p.exec(git.NewCommand(p.ctx, "update-ref", "--no-deref", "-d").AddDynamicArguments(ref)); err != nil {
			return s, err
		}
		s.Done = true
	}
	return s, nil
}

// prunePacks finds the packs and loose files that hold the objects, removes the keep files of those packs (a kept
// pack is never repacked), then runs `git gc --prune=now`, which drops every unreachable object, cruft packs
// included.
func (p *purge) prunePacks() (*Step, error) {
	s := &Step{Name: "retired_packs", Items: []string{}}
	objectsDir := filepath.Join(p.dir, "objects")
	want := map[string]bool{}
	for _, obj := range p.report.Objects {
		want[obj.ID] = true
		if _, err := os.Stat(filepath.Join(objectsDir, obj.ID[:2], obj.ID[2:])); err == nil {
			s.Items = append(s.Items, "loose "+obj.ID)
		}
	}
	idxs, err := filepath.Glob(filepath.Join(objectsDir, "pack", "*.idx"))
	if err != nil {
		return nil, err
	}
	var keeps []string
	for _, idx := range idxs {
		f, err := os.Open(idx)
		if err != nil {
			return nil, err
		}
		var stdout strings.Builder
		err = git.NewCommand(p.ctx, "show-index").AddOptionFormat("--object-format=%s", p.repo.ObjectFormatName).
			Run(&git.RunOpts{Dir: p.dir, Stdin: f, Stdout: &stdout})
		f.Close()
		if err != nil {
			return nil, err
		}
		holds := false
		for _, l := range lines(stdout.String()) {
			if fields := strings.Fields(l); len(fields) >= 2 && want[fields[1]] {
				holds = true
				break
			}
		}
		if !holds {
			continue
		}
		pack := strings.TrimSuffix(idx, ".idx")
		item := "pack " + filepath.Base(pack)
		if _, err := os.Stat(pack + ".keep"); err == nil {
			item += " (kept)"
			keeps = append(keeps, pack+".keep")
		}
		if _, err := os.Stat(pack + ".mtimes"); err == nil {
			item += " (cruft)"
		}
		s.Items = append(s.Items, item)
	}
	if _, err := os.Stat(filepath.Join(objectsDir, "info", "alternates")); err == nil {
		s.Note = "the repository borrows objects from another (objects/info/alternates): purge that one as well"
	}
	if p.opts.DryRun || len(s.Items) == 0 {
		return s, nil
	}
	for _, keep := range keeps {
		if err := os.Remove(keep); err != nil {
			return s, err
		}
	}
	_, err = p.exec(git.NewCommand(p.ctx, "gc", "--prune=now", "--quiet"))
	s.Done = err == nil
	return s, err
}

func (p *purge) listCopies(name string, store CopyStore) (*Step, []Copy, error) {
	s := &Step{Name: name, Items: []string{}}
	if store == nil {
		s.Note = "this instance keeps no list of them"
		return s, nil, nil
	}
	copies, err := store.List(p.ctx, p.repo)
	for _, c := range copies {
		s.Items = append(s.Items, fmt.Sprintf("%s (%s)", c.ID, c.Created.UTC().Format(time.RFC3339)))
	}
	return s, copies, err
}

// snapshots reports the snapshots taken before now: they may hold the objects, and gitdepo doesn't delete them.
func (p *purge) snapshots() (*Step, error) {
	s, _, err := p.listCopies("snapshots", Snapshots)
	if Snapshots == nil {
		share := p.repo.StorageShare
		if share == "" {
			share = "the repository root (" + setting.RepoRootPath + ")"
		}
		s.Note = "this instance keeps no list of snapshots: check the snapshots of " + share
	} else if len(s.Items) > 0 {
		s.Note = "these snapshots may still hold the objects: delete them or let them expire"
	}
	return s, err
}

// exportChains reports the export chains of the repository and drops them with DropExportChains.
func (p *purge) exportChains() (*Step, error) {
	s, copies, err := p.listCopies("export_chains", ExportChains)
	if err != nil || len(copies) == 0 {
		return s, err
	}
	if !p.opts.DropExportChains || p.opts.DryRun {
		s.Note = "these export chains may still hold the objects: run again with drop_export_chains to drop them"
		return s, nil
	}
	ids := make([]string, 0, len(copies))
	for _, c := range copies {
		ids = append(ids, c.ID)
	}
	if err := ExportChains.Drop(p.ctx, p.repo, ids); err != nil {
		return s, err
	}
	s.Done = true
	return s, nil
}

// lockExclusive holds the repository's write lock exclusively: every change of git data, a push included, waits.
// It waits at most [repository] STORAGE_MOVE_LOCK_TIMEOUT for running changes to end.
func lockExclusive(ctx context.Context, repoID int64) (context.Context, func(), error) {
	lockCtx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(setting.RepoStorage.MoveLockTimeout, cancel)
	held, release, err := globallock.WLock(lockCtx, repo_module.WriteLockKey(repoID))
	if !timer.Stop() {
		if err == nil {
			release()
		}
		cancel()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, ErrBusy
	}
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return context.WithValue(held, repo_module.WriteHeldKey(repoID), true), func() {
		release()
		cancel()
	}, nil
}
