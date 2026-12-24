// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package secretpurge removes objects a user rewrote out of a repository's history from every place gitdepo keeps
// them: reflogs, trial-merge refs, retired packs and the copies it can delete (bundles among them), and reports the
// snapshots that may still hold them. gitdepo doesn't rewrite history itself: the objects must no longer be
// reachable from the repository's branches, tags and pull request heads. See docs/backup-pull-requests-and-purge.md.
package secretpurge

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"forgejo.org/models/db"
	pull_model "forgejo.org/models/pull"
	repo_model "forgejo.org/models/repo"
	"forgejo.org/modules/git"
	"forgejo.org/modules/git/packcache"
	"forgejo.org/modules/globallock"
	"forgejo.org/modules/log"
	repo_module "forgejo.org/modules/repository"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/storage"
	"forgejo.org/modules/util"
	"forgejo.org/services/repobundle"
	"forgejo.org/services/repomove"
)

// MaxObjects is the most objects one purge takes.
const MaxObjects = 1000

// ErrBusy is returned when a push or another change of the repository's git data didn't end in time for a purge.
var ErrBusy = errors.New("the repository is being changed: try again later")

// ErrMoving is returned for a purge of a repository whose storage move runs: the move copies objects to its target
// without the write lock, so a purge would miss that copy.
var ErrMoving = errors.New("the repository is being moved to other storage: purge once the move ended")

// Copy is a stored copy of a repository's data, taken before the purge, that may still hold the objects.
type Copy struct {
	ID      string    `json:"id"`
	Created time.Time `json:"created"`
}

// CopyStore lists the stored copies of a repository.
type CopyStore interface {
	List(ctx context.Context, repo *repo_model.Repository) ([]Copy, error)
}

// Snapshots is set by the service that keeps snapshots; nil means this instance keeps no list of them.
var Snapshots CopyStore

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
	// left is set when a copy that may hold the objects (an old copy of a storage move, a bundle) remains
	left           bool
	bundlesDeleted int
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

// Purge runs the ordered removal on repo: reflog expiry, trial-merge refs, retired packs, the old copies of storage
// moves, the pack cache and stored archives, then reports snapshots and the repository's bundles (deleting these
// with DropExportChains), and checks that every object is gone. A dry run changes nothing. A real run holds the
// repository's write lock exclusively, so no push runs during `git gc --prune=now`, and is refused while a storage
// move runs. Every run is recorded in the audit log before anything is removed.
func Purge(ctx context.Context, repo *repo_model.Repository, opts Options) (*Report, error) {
	objects, err := ParseObjects(repo, opts.Objects)
	if err != nil {
		return nil, err
	}
	opts.Objects = objects
	if !opts.DryRun {
		// a bundle being written now may hold the objects: wait for it, and keep new ones out until the purge ends.
		// Taken first, so pushes don't wait behind the exclusive lock meanwhile.
		bundleCtx, releaseBundle, err := globallock.Lock(ctx, repobundle.LockKey(repo.ID))
		if err != nil {
			return nil, err
		}
		defer releaseBundle()
		held, release, err := lockExclusive(bundleCtx, repo.ID)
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
	moving, err := repo_model.HasActiveRepoMove(ctx, repo.ID)
	if err != nil {
		return nil, err
	}
	if moving && !opts.DryRun {
		return nil, ErrMoving
	}
	// recorded before anything is removed: a purge that can't be recorded doesn't run
	if err := repo_model.RecordRepo(ctx, "repo.objects.purged", repo, map[string]any{"objects": objects, "dry_run": opts.DryRun}); err != nil {
		return nil, err
	}
	p := &purge{ctx: ctx, repo: repo, dir: repo.RepoPath(), opts: opts, report: &Report{DryRun: opts.DryRun}}
	move := &Step{Name: "storage_move", Items: []string{}}
	if moving {
		move.Note = "the repository is being moved to other storage: a real purge waits until the move ended"
	}
	p.report.Steps = append(p.report.Steps, move)
	if err := p.run(); err != nil {
		return nil, err
	}
	if !opts.DryRun {
		// the objects are gone already: a failure to record the outcome is only logged
		if err := repo_model.RecordRepo(ctx, "repo.objects.purge_finished", repo, map[string]any{
			"objects": objects, "complete": p.report.Complete, "counts": map[string]any{"bundles_deleted": p.bundlesDeleted},
		}); err != nil {
			log.Error("Recording the purge of repository %d: %v", repo.ID, err)
		}
	}
	return p.report, nil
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
		p.keptMoveCopies,
		p.packCache,
		p.archives,
		p.snapshots,
		p.exportChains,
	} {
		s, err := step()
		if err != nil {
			return err
		}
		p.report.Steps = append(p.report.Steps, s)
	}
	p.report.Complete = !p.opts.DryRun && !p.left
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

// keptMoveCopies removes the old copies that finished storage moves keep for a rollback: they hold the objects too.
func (p *purge) keptMoveCopies() (*Step, error) {
	s := &Step{Name: "kept_move_copies", Items: []string{}}
	moves, err := repo_model.FindRepoMoves(p.ctx, p.repo.ID)
	if err != nil {
		return nil, err
	}
	for _, m := range moves {
		if m.State != repo_model.RepoMoveDone || m.RetainUntil == 0 {
			continue
		}
		s.Items = append(s.Items, strconv.FormatInt(m.ID, 10))
		if p.opts.DryRun {
			continue
		}
		removed, err := repomove.RemoveKeptCopy(p.ctx, m)
		if err != nil {
			return s, err
		}
		if !removed {
			// a rollback fills it now: the purge is not complete
			s.Note = "a rollback of a move fills its old copy: purge again once it ended"
			p.left = true
			continue
		}
		s.Done = true
	}
	return s, nil
}

// packCache removes the repository's cached packs (git.cache) on this instance: they may hold the objects.
func (p *purge) packCache() (*Step, error) {
	s := &Step{Name: "pack_cache", Items: []string{}}
	if !setting.GitCache.Enabled {
		return s, nil
	}
	s.Note = "only the cache of this instance: run the purge on every instance with its own cache"
	if p.opts.DryRun {
		return s, nil
	}
	if err := packcache.PurgeRepo(git.PackCacheOptions(), p.repo.ID); err != nil {
		return s, err
	}
	s.Done = true
	return s, nil
}

// archives deletes the repository's stored archives; they are built again when asked for.
func (p *purge) archives() (*Step, error) {
	s := &Step{Name: "archives", Items: []string{}}
	var archives []*repo_model.RepoArchiver
	if err := db.GetEngine(p.ctx).Where("repo_id = ?", p.repo.ID).Find(&archives); err != nil {
		return nil, err
	}
	for _, a := range archives {
		s.Items = append(s.Items, a.RelativePath())
		if p.opts.DryRun {
			continue
		}
		if _, err := db.DeleteByID[repo_model.RepoArchiver](p.ctx, a.ID); err != nil {
			return s, err
		}
		if err := storage.RepoArchives.Delete(a.RelativePath()); err != nil {
			return s, err
		}
		s.Done = true
	}
	return s, nil
}

// snapshots reports the snapshots taken before now: they may hold the objects, and gitdepo doesn't delete them.
func (p *purge) snapshots() (*Step, error) {
	s := &Step{Name: "snapshots", Items: []string{}}
	if Snapshots == nil {
		share := p.repo.StorageShare
		if share == "" {
			share = "the repository root (" + setting.RepoRootPath + ")"
		}
		s.Note = "this instance keeps no list of snapshots: check the snapshots of " + share
		return s, nil
	}
	copies, err := Snapshots.List(p.ctx, p.repo)
	for _, c := range copies {
		s.Items = append(s.Items, fmt.Sprintf("%s (%s)", c.ID, c.Created.UTC().Format(time.RFC3339)))
	}
	if len(s.Items) > 0 {
		s.Note = "these snapshots may still hold the objects: delete them or let them expire"
	}
	return s, err
}

// exportChains lists the repository's bundles ([backups]): any of them, written before the history was rewritten,
// may hold the objects. With DropExportChains a real run deletes them all (the next scheduled export writes a new full
// bundle); a purge that leaves one is not complete.
func (p *purge) exportChains() (*Step, error) {
	s := &Step{Name: "export_chains", Items: []string{}}
	bundles, err := repo_model.FindRepoBundles(p.ctx, p.repo.ID)
	if err != nil {
		return nil, err
	}
	named := map[string]bool{}
	for _, b := range bundles {
		item := fmt.Sprintf("bundle %d of chain %d (%s)", b.ID, b.ChainID(), b.CreatedUnix.AsTime().UTC().Format(time.RFC3339))
		if b.OffClusterUnix != 0 {
			item += ", copied off-cluster"
		}
		s.Items = append(s.Items, item)
		named[b.Path] = true
	}
	// a file whose row was never written (a failed export that couldn't remove it)
	var strays []string
	if setting.Backups.Enabled {
		err := repobundle.Store().IterateObjects(strconv.FormatInt(p.repo.ID, 10), func(path string, _ storage.Object) error {
			if path = filepath.ToSlash(path); !named[path] {
				strays = append(strays, path)
				s.Items = append(s.Items, "file "+path+" (no bundle)")
			}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	if len(s.Items) == 0 {
		return s, nil
	}
	if p.opts.DryRun || !p.opts.DropExportChains {
		s.Note = "these bundles may still hold the objects: run again with drop_export_chains to delete them"
		p.left = true
		return s, nil
	}
	n, err := repobundle.DeleteBundles(p.ctx, bundles)
	p.bundlesDeleted = n
	var held repobundle.ErrOffClusterHeld
	isHeld := errors.As(err, &held)
	if err != nil && !isHeld {
		log.Error("Purge of repository %d: %v", p.repo.ID, err)
		s.Note = fmt.Sprintf("%d of %d bundles could not be deleted: run again", len(bundles)-n, len(bundles))
		p.left = true
		return s, nil
	}
	for _, path := range strays {
		if err := repobundle.Store().Delete(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Error("Purge of repository %d: delete %s: %v", p.repo.ID, path, err)
			s.Note = "a bundle file could not be deleted: run again"
			p.left = true
			return s, nil
		}
	}
	if isHeld {
		if held.Until == 0 {
			s.Note = "bundles were copied off-cluster, but [backups_offcluster] is off: turn it on and run again to delete the copies"
		} else {
			s.Note = "the off-cluster copies of some bundles are held by their immutability policy until " +
				held.Until.AsTime().UTC().Format(time.RFC3339) + ": their local files are deleted, run again after that date"
		}
		p.left = true
		return s, nil
	}
	s.Done = true
	s.Note = "the next scheduled export writes a new full bundle"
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
